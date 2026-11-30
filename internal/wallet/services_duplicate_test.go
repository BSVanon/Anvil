package wallet

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"sync/atomic"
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

func TestWalletTxIDLessDuplicateDoesNotPopulateAcceptanceCache(t *testing.T) {
	tests := []struct {
		name, kind, duplicate string
		status                int
	}{
		{"WhatsOnChain 257", txrelay.BroadcasterWhatsOnChain, `{"code":257}`, http.StatusBadRequest},
		{"Bitails minus 27", txrelay.BroadcasterBitails, `{"error":{"code":-27}}`, http.StatusCreated},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			tx, beef := walletTestTransaction(t)
			var posts atomic.Int32
			useWalletTestTransport(t, func(*http.Request) (*http.Response, error) {
				if posts.Add(1) == 1 {
					return httpResponse(test.status, test.duplicate), nil
				}
				switch test.kind {
				case txrelay.BroadcasterWhatsOnChain:
					body, _ := json.Marshal(tx.TxID().String())
					return httpResponse(http.StatusOK, string(body)), nil
				default:
					body, _ := json.Marshal(map[string]string{"txid": tx.TxID().String()})
					return httpResponse(http.StatusOK, string(body)), nil
				}
			})
			arc := txrelay.NewARCClientFromBroadcasters([]txrelay.BroadcasterEndpoint{{
				Kind: test.kind, URL: "http://wallet-duplicate.test",
			}})
			arc.SetStatusInfoFetcher(func(context.Context, string) ([]byte, error) {
				return nil, errors.New("status unavailable")
			})
			services := NewAnvilServices(nil, nil, txrelay.NewBroadcaster(txrelay.NewMempool(), arc, slog.Default()))
			txid := tx.TxID().String()
			first, err := services.PostFromBEEF(context.Background(), beef, []string{txid})
			if err != nil {
				t.Fatal(err)
			}
			posted := first[0].PostedBEEFResult.TxIDResults[0]
			if posted.Result == wdk.PostedTxIDResultSuccess || services.broadcasts.accepted.contains(txid) {
				t.Fatalf("txid-less duplicate became success/cache entry: %+v", posted)
			}

			second, err := services.PostFromBEEF(context.Background(), beef, []string{txid})
			if err != nil {
				t.Fatal(err)
			}
			posted = second[0].PostedBEEFResult.TxIDResults[0]
			if posted.Result != wdk.PostedTxIDResultSuccess || posts.Load() != 2 {
				t.Fatalf("second bound submit = %+v; posts=%d", posted, posts.Load())
			}
		})
	}
}

func TestWalletCoordinatorRejectsMismatchedSuccess(t *testing.T) {
	coordinator := newWalletBroadcastCoordinator()
	result := coordinator.do("requested", func() wdk.PostedTxID {
		return wdk.PostedTxID{Result: wdk.PostedTxIDResultSuccess, TxID: "different"}
	})
	if result.Result == wdk.PostedTxIDResultSuccess || result.TxID != "requested" || coordinator.accepted.contains("requested") {
		t.Fatalf("mismatched success escaped coordinator: %+v", result)
	}
}
