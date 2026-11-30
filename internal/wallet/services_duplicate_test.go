package wallet

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"testing"

	"github.com/BSVanon/Anvil/internal/txrelay"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

func TestWalletResubmissionAcceptsBoundMinedProbe(t *testing.T) {
	tx, beef := walletTestTransaction(t)
	useWalletTestTransport(t, func(request *http.Request) (*http.Response, error) {
		if request.Method == http.MethodGet {
			body, _ := json.Marshal(txrelay.ARCResponse{
				TxID: tx.TxID().String(), Status: "MINED", BlockHeight: 10,
			})
			return httpResponse(http.StatusOK, string(body)), nil
		}
		body, _ := json.Marshal(txrelay.ARCResponse{
			TxID: tx.TxID().String(), Status: "DOUBLE_SPEND_ATTEMPTED",
		})
		return httpResponse(http.StatusOK, string(body)), nil
	})
	services := NewAnvilServices(nil, nil, txrelay.NewBroadcaster(
		txrelay.NewMempool(), txrelay.NewARCClient("http://wallet-probe.test", ""), slog.Default(),
	))
	result, err := services.PostFromBEEF(context.Background(), beef, []string{tx.TxID().String()})
	if err != nil {
		t.Fatal(err)
	}
	posted := result[0].PostedBEEFResult.TxIDResults[0]
	if posted.Result != wdk.PostedTxIDResultSuccess || posted.Error != nil {
		t.Fatalf("wallet result=%s error=%v data=%q", posted.Result, posted.Error, posted.Data)
	}
}
