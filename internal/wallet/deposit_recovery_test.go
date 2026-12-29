package wallet

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/entity"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
	"github.com/stretchr/testify/require"
)

func TestDepositReplayRejectsTerminalAction(t *testing.T) {
	for _, status := range []wdk.TxStatus{wdk.TxStatusFailed, wdk.TxStatusAborted} {
		t.Run(string(status), func(t *testing.T) {
			nw, _ := newStorageBroadcastWallet(t)
			args, txid := unminedDepositFixture(t, nw)
			walk := &acceptingDepositWalk{t: t}
			first, err := nw.Deposit(t.Context(), args, walk)
			require.NoError(t, err)
			require.EqualValues(t, 100_000, first.DefaultBalance)

			if status == wdk.TxStatusFailed {
				nw.services.setChainEvidence(newFakeEvidence())
				applyDoubleSpendReport(t, nw, txid)
				balance, err := BasketSatoshis(t.Context(), nw.Wallet(), "default", "anvil")
				require.NoError(t, err)
				require.Zero(t, balance)
			} else {
				actions, err := nw.provider.TransactionEntity().Read().TxID().Equals(txid).Find(t.Context())
				require.NoError(t, err)
				require.Len(t, actions, 1)
				require.NoError(t, nw.provider.TransactionEntity().Update(t.Context(), &entity.TransactionUpdateSpecification{
					ID: actions[0].ID, Status: &status,
				}))
			}
			require.Equal(t, status, storageTransactionStatus(t, nw, txid))
			replay, err := nw.Deposit(t.Context(), args, walk)
			require.ErrorIs(t, err, DepositRejected)
			require.Nil(t, replay)
			require.Equal(t, 1, walk.calls)
		})
	}
}

func TestDepositReplayConflictsWithReplacementWallet(t *testing.T) {
	nw, _ := newStorageBroadcastWallet(t)
	args, txid := unminedDepositFixture(t, nw)
	_, err := nw.Deposit(t.Context(), args, &acceptingDepositWalk{t: t})
	require.NoError(t, err)
	records, err := os.ReadFile(nw.depositPath)
	require.NoError(t, err)
	other, err := ec.NewPrivateKey()
	require.NoError(t, err)

	for _, tc := range []struct {
		name, wif string
	}{
		{name: "fresh database", wif: testWIF},
		{name: "different identity", wif: other.Wif()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, filepath.Base(nw.depositPath))
			require.NoError(t, os.WriteFile(path, records, 0o600))
			var logs bytes.Buffer
			replacement, err := New(tc.wif, dir, nw.services.headerStore, nil, nil, nil, slog.New(slog.NewTextHandler(&logs, nil)))
			require.NoError(t, err)
			t.Cleanup(replacement.Close)
			walk := &acceptingDepositWalk{t: t}
			result, err := replacement.Deposit(t.Context(), args, walk)
			require.ErrorIs(t, err, DepositConflict)
			require.Nil(t, result)
			require.Zero(t, walk.calls)
			balance, err := BasketSatoshis(t.Context(), replacement.Wallet(), "default", "anvil")
			require.NoError(t, err)
			require.Zero(t, balance)
			written, readErr := os.ReadFile(path)
			require.NoError(t, readErr)
			require.Equal(t, records, written)
			replacement.Close()
			require.Regexp(t, `(?m) msg="wallet deposit conflict"$`, logs.String())
			require.NotContains(t, logs.String(), txid)
			require.Equal(t, 1, bytes.Count(logs.Bytes(), []byte("wallet deposit conflict")))
		})
	}
}

func TestDepositColdStartConcurrentInternalize(t *testing.T) {
	nw, _ := newStorageBroadcastWallet(t)
	args, txid := unminedDepositFixture(t, nw)
	body, err := json.Marshal(args)
	require.NoError(t, err)
	mux := http.NewServeMux()
	nw.RegisterRoutes(mux, func(next http.HandlerFunc) http.HandlerFunc { return next })
	request := httptest.NewRequest(http.MethodPost, "/wallet/internalize", bytes.NewReader(body))
	response := httptest.NewRecorder()

	atWalk := make(chan struct{})
	start := make(chan struct{})
	depositDone := make(chan error, 1)
	legacyDone := make(chan struct{})
	walk := &acceptingDepositWalk{t: t, onPost: func() {
		close(atWalk)
		<-start
	}}
	go func() {
		_, err := nw.Deposit(t.Context(), args, walk)
		depositDone <- err
	}()
	select {
	case <-atWalk:
	case err := <-depositDone:
		t.Fatalf("deposit stopped before the walk: %v", err)
	}
	go func() {
		<-start
		mux.ServeHTTP(response, request)
		close(legacyDone)
	}()
	close(start)
	depositErr := <-depositDone
	<-legacyDone
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	if depositErr != nil {
		require.ErrorIs(t, depositErr, DepositConflict)
	}
	rows, err := nw.provider.OutputsEntity().Read().TxID().Equals(txid).Find(t.Context())
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.EqualValues(t, 100_000, rows[0].Satoshis)
}

func TestDepositSweepsStaleStagingFilesOnOpen(t *testing.T) {
	infra := newTestInfra(t)
	dir := t.TempDir()
	live := []byte(`{}`)
	kept := []string{"wallet-deposits.json", "wallet-deposits.json.tmp", "wallet-deposits.json.1.bak", "other.json.1.tmp"}
	stale := []string{"wallet-deposits.json.123.tmp", "wallet-deposits.json.456.tmp"}
	for _, name := range append(kept, stale...) {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), live, 0o600))
	}
	nw, err := New(testWIF, dir, infra.hs, infra.ps, nil, nil, slog.New(slog.DiscardHandler))
	require.NoError(t, err)
	t.Cleanup(nw.Close)
	for _, name := range stale {
		require.NoFileExists(t, filepath.Join(dir, name))
	}
	for _, name := range kept {
		data, err := os.ReadFile(filepath.Join(dir, name))
		require.NoError(t, err)
		require.Equal(t, live, data)
	}
}
