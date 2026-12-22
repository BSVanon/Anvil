package wallet

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"

	sdk "github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
	"github.com/stretchr/testify/require"
)

func legacyDepositInternalize(t *testing.T, nw *NodeWallet, args sdk.InternalizeActionArgs) {
	t.Helper()
	body, err := json.Marshal(args)
	require.NoError(t, err)
	rec := httptest.NewRecorder()
	nw.handleInternalize(rec, httptest.NewRequest(http.MethodPost, "/wallet/internalize", bytes.NewReader(body)))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
}

func TestDepositConflictsWithFailedOrSendingLegacyAction(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mode   int32
		status wdk.TxStatus
	}{
		{"failed", storageAnswerRefused, wdk.TxStatusFailed},
		{"sending", storageAnswerAmbiguous, wdk.TxStatusSending},
	} {
		t.Run(tc.name, func(t *testing.T) {
			nw, state := newStorageBroadcastWallet(t)
			args, txid := unminedDepositFixture(t, nw)
			args.Description, args.Labels = depositDescription, []string{depositLabel}
			state.Store(tc.mode)
			legacyDepositInternalize(t, nw, args)
			actions, err := nw.provider.TransactionEntity().Read().TxID().Equals(txid).Find(t.Context())
			require.NoError(t, err)
			require.Len(t, actions, 1)
			require.Equal(t, tc.status, actions[0].Status)

			walk := &acceptingDepositWalk{t: t}
			result, err := nw.Deposit(t.Context(), args, walk)
			require.ErrorIs(t, err, DepositConflict)
			require.Nil(t, result)
			require.Zero(t, walk.calls)
		})
	}
}

func TestDepositReplaySelectionSurvivesLegacyMerge(t *testing.T) {
	nw, _ := newStorageBroadcastWallet(t)
	first, _ := unminedDepositFixtureWithSecondOutput(t, nw, true)
	second := first.Outputs[0]
	second.OutputIndex = 1
	legacy := first
	legacy.Outputs = []sdk.InternalizeOutput{second}

	walk := &acceptingDepositWalk{t: t}
	result, err := nw.Deposit(t.Context(), first, walk)
	require.NoError(t, err)
	require.EqualValues(t, 100_000, result.Satoshis)
	legacyDepositInternalize(t, nw, legacy)
	replay, err := nw.Deposit(t.Context(), first, nil)
	require.NoError(t, err)
	require.EqualValues(t, 100_000, replay.Satoshis)
	require.EqualValues(t, 140_000, replay.DefaultBalance)

	combined := first
	combined.Outputs = []sdk.InternalizeOutput{first.Outputs[0], second}
	_, err = nw.Deposit(t.Context(), combined, walk)
	require.ErrorIs(t, err, DepositConflict)
	require.Equal(t, 1, walk.calls)
}

func TestDepositRecordsSelectionWhenLegacyWinsInsert(t *testing.T) {
	nw, _ := newStorageBroadcastWallet(t)
	args, txid := unminedDepositFixtureWithSecondOutput(t, nw, true)
	legacy := args
	otherOutput := args.Outputs[0]
	otherOutput.OutputIndex = 1
	legacy.Outputs = []sdk.InternalizeOutput{otherOutput}
	walk := &acceptingDepositWalk{t: t, onPost: func() {
		legacyDepositInternalize(t, nw, legacy)
	}}
	result, err := nw.Deposit(t.Context(), args, walk)
	require.NoError(t, err)
	require.Equal(t, txid, result.TxID)
	require.EqualValues(t, 100_000, result.Satoshis)
	require.EqualValues(t, 140_000, result.DefaultBalance)
	replay, err := nw.Deposit(t.Context(), args, nil)
	require.NoError(t, err)
	require.Equal(t, result, replay)
	_, err = nw.Deposit(t.Context(), legacy, nil)
	require.ErrorIs(t, err, DepositConflict)
}

func TestDepositConflictsWhenCreditSurvivesRecordWriteFailure(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "wallet-deposits.json")
	infra := newTestInfra(t)
	open := func() *NodeWallet {
		nw, err := New(testWIF, dir, infra.hs, infra.ps, nil, nil, slog.Default())
		require.NoError(t, err)
		t.Cleanup(nw.Close)
		return nw
	}
	nw := open()
	args, txid := unminedDepositFixture(t, nw)
	walk := &acceptingDepositWalk{t: t}
	watchWalletStorage(t, walletStorageSpans{end: func(name string) {
		if name == "StorageProvider-InternalizeAction" {
			// Prevent the atomic rename after the wallet has internalized.
			require.NoError(t, os.Mkdir(path, 0o700))
		}
	}})
	result, err := nw.Deposit(t.Context(), args, walk)
	require.ErrorIs(t, err, DepositUnavailable)
	require.Nil(t, result)
	balance, err := BasketSatoshis(t.Context(), nw.Wallet(), "default", "anvil")
	require.NoError(t, err)
	require.EqualValues(t, 100_000, balance)

	require.NoError(t, os.Remove(path))
	nw.Close()
	nw = open()
	result, err = nw.Deposit(t.Context(), args, walk)
	require.ErrorIs(t, err, DepositConflict)
	require.Nil(t, result)
	require.Equal(t, 1, walk.calls)
	balance, err = BasketSatoshis(t.Context(), nw.Wallet(), "default", "anvil")
	require.NoError(t, err)
	require.EqualValues(t, 100_000, balance)
	rows, err := nw.provider.OutputsEntity().Read().TxID().Equals(txid).Find(t.Context())
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.NoFileExists(t, path)
}

func TestDepositConcurrentRetryWithReorderedOutputs(t *testing.T) {
	nw, _ := newStorageBroadcastWallet(t)
	args, _ := unminedDepositFixtureWithSecondOutput(t, nw, true)
	second := args.Outputs[0]
	second.OutputIndex = 1
	args.Outputs = append(args.Outputs, second)
	reversed := args
	reversed.Outputs = []sdk.InternalizeOutput{second, args.Outputs[0]}
	walk := &acceptingDepositWalk{t: t}
	var wg sync.WaitGroup
	for _, request := range []sdk.InternalizeActionArgs{args, reversed} {
		wg.Go(func() {
			result, err := nw.Deposit(t.Context(), request, walk)
			if err != nil || result.Satoshis != 140_000 || result.DefaultBalance != 140_000 {
				t.Errorf("deposit result=%+v error=%v", result, err)
			}
		})
	}
	wg.Wait()
	require.Equal(t, 1, walk.calls)
}
