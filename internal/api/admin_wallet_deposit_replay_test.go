package api

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/headers"
	"github.com/BSVanon/Anvil/internal/netguard"
	anvilstorage "github.com/BSVanon/Anvil/internal/storage"
	"github.com/BSVanon/Anvil/internal/txrelay"
	anvilwallet "github.com/BSVanon/Anvil/internal/wallet"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/transaction"
	sdk "github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/stretchr/testify/require"
)

func TestAdminWalletDepositConflictsAfterAdvertSpendAndBasketInsertion(t *testing.T) {
	for _, name := range []string{"recorded", "no record"} {
		t.Run(name, func(t *testing.T) {
			f, dir := depositAdvertFixture(t)
			first := f.deposit(t, f.args)
			require.Equal(t, http.StatusOK, first.Code, first.Body.String())
			require.EqualValues(t, depositTestSats, f.balance(t))

			// Accept the advert and count any subsequent deposit network walk.
			netguard.SetRoundTripperForTest(t, paymentRoundTripFunc(func(r *http.Request) (*http.Response, error) {
				raw, err := io.ReadAll(r.Body)
				if err != nil {
					return nil, err
				}
				tx, err := transaction.NewTransactionFromBytes(raw)
				if err != nil {
					return nil, err
				}
				txid := tx.TxID().String()
				if txid == f.txid {
					f.walks.Add(1)
				}
				body, err := json.Marshal(txrelay.ARCResponse{TxID: txid, Status: "SEEN_ON_NETWORK"})
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(body))}, err
			}))
			spendDepositOnAdvert(t, f)
			balance := f.balance(t)
			moveLegacyDeposit(t, f)
			require.Equal(t, balance, f.balance(t))
			if name == "no record" {
				require.NoError(t, os.Remove(filepath.Join(dir, "wallet-deposits.json")))
			}

			retry := f.deposit(t, f.args)
			assertDepositCode(t, retry, http.StatusConflict, "ERR_DEPOSIT_CONFLICT")
			require.Equal(t, balance, f.balance(t))
			require.EqualValues(t, 1, f.walks.Load())
		})
	}
}

func TestAdminWalletDepositConflictsAfterLegacyWritesDuringWalk(t *testing.T) {
	for _, name := range []string{"basket move", "toolbox unlink"} {
		t.Run(name, func(t *testing.T) {
			f, dir := depositAdvertFixture(t)
			atWalk, releaseWalk := make(chan struct{}), make(chan struct{})
			waiting := true
			netguard.SetRoundTripperForTest(t, paymentRoundTripFunc(func(r *http.Request) (*http.Response, error) {
				raw, err := io.ReadAll(r.Body)
				if err != nil {
					return nil, err
				}
				tx, err := transaction.NewTransactionFromBytes(raw)
				if err != nil {
					return nil, err
				}
				txid := tx.TxID().String()
				if txid == f.txid && f.walks.Add(1) == 1 {
					close(atWalk)
					select {
					case <-releaseWalk:
					case <-r.Context().Done():
						return nil, r.Context().Err()
					}
				}
				body, err := json.Marshal(txrelay.ARCResponse{TxID: txid, Status: "SEEN_ON_NETWORK"})
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(body))}, err
			}))

			done := make(chan *httptest.ResponseRecorder, 1)
			body, err := json.Marshal(f.args)
			require.NoError(t, err)
			go func() {
				done <- tokenAdminRequest(f.server, http.MethodPost, adminWalletDepositPath, depositTestToken, string(body))
			}()
			defer func() {
				if waiting {
					close(releaseWalk)
					waiting = false
					<-done
				}
			}()
			select {
			case <-atWalk:
			case resp := <-done:
				waiting = false
				t.Fatalf("deposit stopped before its walk: %d %s", resp.Code, resp.Body.String())
			case <-time.After(5 * time.Second):
				t.Fatal("deposit did not reach its walk")
			}
			require.Zero(t, f.balance(t))
			legacy := f.args
			legacy.Description = "Receive wallet payment"
			legacyInternalize(t, f, legacy)
			require.EqualValues(t, depositTestSats, f.balance(t))
			spent := spendDepositOnAdvert(t, f)
			balance := f.balance(t)
			if name == "toolbox unlink" {
				_, err := f.wallet.RelinquishOutput(t.Context(), sdk.RelinquishOutputArgs{Basket: "default", Output: spent}, "anvil")
				require.NoError(t, err)
			} else {
				moveLegacyDeposit(t, f)
			}
			require.Equal(t, balance, f.balance(t))

			close(releaseWalk)
			waiting = false
			assertDepositCode(t, <-done, http.StatusConflict, "ERR_DEPOSIT_CONFLICT")
			require.Equal(t, balance, f.balance(t))
			require.NoFileExists(t, filepath.Join(dir, "wallet-deposits.json"))
			walks := f.walks.Load()
			assertDepositCode(t, f.deposit(t, f.args), http.StatusConflict, "ERR_DEPOSIT_CONFLICT")
			require.Equal(t, walks, f.walks.Load())
			require.Equal(t, balance, f.balance(t))
		})
	}
}

func depositAdvertFixture(t *testing.T) (*adminDepositFixture, string) {
	t.Helper()
	hs, err := headers.NewTestStore(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { hs.Close() })
	key, err := ec.NewPrivateKey()
	require.NoError(t, err)
	dir := t.TempDir()
	arc := txrelay.NewARCClient("http://deposit-provider.test", "")
	walk := txrelay.NewBroadcaster(txrelay.NewMempool(), arc, quietLog)
	nw, err := anvilwallet.New(key.Wif(), dir, hs, nil, walk, arc, quietLog)
	require.NoError(t, err)
	t.Cleanup(nw.Close)
	f := adminDepositWalletFixture(t, nw, hs, "SEEN_ON_NETWORK", false, "")
	f.server.broadcaster = walk
	nw.RegisterRoutes(f.server.Mux(), f.server.RequireAuth)
	return f, dir
}

func spendDepositOnAdvert(t *testing.T, f *adminDepositFixture) transaction.Outpoint {
	t.Helper()
	advertiser := anvilstorage.NewAdvertiser(f.wallet, "https://storage.example", nil)
	advert, _, err := advertiser.Mint(t.Context(), anvilstorage.Object{
		ID: "test-object", Hash: strings.Repeat("ab", 32), Size: 10, Expiry: time.Now().Add(time.Hour).Unix(),
	})
	require.NoError(t, err)
	_, tx, _, err := transaction.ParseBeef(advert.BEEF)
	require.NoError(t, err)
	require.Len(t, tx.Inputs, 1)
	require.Equal(t, f.txid, tx.Inputs[0].SourceTXID.String())
	require.Zero(t, tx.Inputs[0].SourceTxOutIndex)
	balance := f.balance(t)
	require.Positive(t, balance)
	require.Less(t, balance, uint64(depositTestSats))
	return transaction.Outpoint{Txid: *tx.Inputs[0].SourceTXID, Index: tx.Inputs[0].SourceTxOutIndex}
}

func moveLegacyDeposit(t *testing.T, f *adminDepositFixture) {
	t.Helper()
	legacy := f.args
	legacy.Description = "Move output to a different basket"
	legacy.Outputs = []sdk.InternalizeOutput{{
		Protocol: sdk.InternalizeProtocolBasketInsertion, InsertionRemittance: &sdk.BasketInsertion{Basket: "moved"},
	}}
	legacyInternalize(t, f, legacy)
}

func legacyInternalize(t *testing.T, f *adminDepositFixture, args sdk.InternalizeActionArgs) {
	t.Helper()
	body, err := json.Marshal(args)
	require.NoError(t, err)
	resp := tokenAdminRequest(f.server, http.MethodPost, "/wallet/internalize", depositTestToken, string(body))
	require.Equal(t, http.StatusOK, resp.Code, resp.Body.String())
	require.Equal(t, "{\"accepted\":true}\n", resp.Body.String())
}
