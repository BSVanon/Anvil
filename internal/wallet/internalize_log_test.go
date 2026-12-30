package wallet

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/testlog"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/script"
	sdk "github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/stretchr/testify/require"
)

func TestInternalizeForeignTransactionDoesNotLogTxID(t *testing.T) {
	capture := testlog.Start(t)
	nw, _ := newStorageBroadcastWallet(t)
	args, txid := unminedDepositFixture(t, nw)
	body, err := json.Marshal(args)
	require.NoError(t, err)

	mux := http.NewServeMux()
	nw.RegisterRoutes(mux, func(h http.HandlerFunc) http.HandlerFunc { return h })
	response := httptest.NewRecorder()
	mux.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/wallet/internalize", bytes.NewReader(body)))
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	var result sdk.InternalizeActionResult
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &result))
	require.True(t, result.Accepted)
	require.True(t, nw.services.broadcaster.Mempool().Has(txid), "internalized transaction must be admitted")
	nw.Close()

	testlog.Check(t, (testlog.Sentinels{TxID: txid}).InOutput(capture.Finish()))
}

func TestPaymentWalletSendLogsOwnTxID(t *testing.T) {
	capture := testlog.Start(t)
	nw, _ := newStorageBroadcastWallet(t)
	fundStorageWallet(t, nw)
	destination, err := ec.NewPrivateKey()
	require.NoError(t, err)
	address, err := script.NewAddressFromPublicKey(destination.PubKey(), true)
	require.NoError(t, err)
	body := `{"to":"` + address.AddressString + `","satoshis":1000,"description":"test wallet send"}`

	response := httptest.NewRecorder()
	nw.handleSend(response, httptest.NewRequest(http.MethodPost, "/wallet/send", strings.NewReader(body)))
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	var result struct {
		TxID string `json:"txid"`
	}
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &result))
	require.NotEmpty(t, result.TxID)
	require.True(t, nw.services.broadcaster.Mempool().Has(result.TxID))
	nw.Close()

	require.Regexp(t, `level=INFO[^\n]*wallet transaction admitted to mempool[^\n]*txid=`+result.TxID, capture.Finish().AnvilLog)
}

func TestInternalizePendingTransactionSendWithDoesNotLogTxID(t *testing.T) {
	capture := testlog.Start(t)
	nw, state := newStorageBroadcastWallet(t)
	args, txid := unminedDepositFixture(t, nw)
	state.Store(storageAnswerAmbiguous)
	legacyDepositInternalize(t, nw, args)

	state.Store(storageAnswerAccepted)
	id, err := chainhash.NewHashFromHex(txid)
	require.NoError(t, err)
	delayed := false
	result, err := nw.Wallet().CreateAction(t.Context(), sdk.CreateActionArgs{
		Description: "Retry pending wallet transaction",
		Options: &sdk.CreateActionOptions{
			SendWith: []chainhash.Hash{*id}, AcceptDelayedBroadcast: &delayed,
		},
	}, "anvil")
	require.NoError(t, err)
	require.Len(t, result.SendWithResults, 1)
	require.Equal(t, sdk.ActionResultStatusUnproven, result.SendWithResults[0].Status)
	nw.Close()

	testlog.Check(t, (testlog.Sentinels{TxID: txid}).InOutput(capture.Finish()))
}
