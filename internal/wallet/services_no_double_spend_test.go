package wallet

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/txrelay"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

// TestPostFromBEEFNeverReportsADoubleSpend pins S2-2 protection (b): no
// answer this node's wallet post gives the toolbox is a double spend. The
// toolbox's network re-check of a double-spend verdict
// (confirmDoubleSpends) runs only on a post whose aggregated status is
// doubleSpend, which needs a result marked DoubleSpend; CompetingTxs is the
// evidence that would then fail the transaction. Whatever the broadcaster
// answers, a conflict and its competing transactions included, for the
// transaction itself or for its ancestor, and when the post panics, every
// result carries neither, and the toolbox's own aggregation of the post
// finds no double spend.
func TestPostFromBEEFNeverReportsADoubleSpend(t *testing.T) {
	competing := strings.Repeat("c", 64)
	answers := map[string]func(txid string) *http.Response{
		"MINED":                  arcBody("MINED", ""),
		"SEEN_ON_NETWORK":        arcBody("SEEN_ON_NETWORK", ""),
		"SEEN_IN_ORPHAN_MEMPOOL": arcBody("SEEN_IN_ORPHAN_MEMPOOL", ""),
		"STORED":                 arcBody("STORED", ""),
		"REJECTED":               arcBody("REJECTED", ""),
		"REJECTED conflict": arcBody("REJECTED",
			`,"extraInfo":"txn-mempool-conflict","competingTxs":["`+competing+`"]`),
		"DOUBLE_SPEND_ATTEMPTED": arcBody("DOUBLE_SPEND_ATTEMPTED",
			`,"extraInfo":"double spend attempted","competingTxs":["`+competing+`"]`),
		"HTTP 465": func(string) *http.Response { return httpResponse(465, "double spend detected") },
		"HTTP 460": func(string) *http.Response { return httpResponse(460, "request could not be parsed") },
	}
	for name, answer := range answers {
		for _, from := range []int{0, 1} { // the root answers so, or the root is accepted and the rest answer so
			for _, panics := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/from%d/panics=%v", name, from, panics), func(t *testing.T) {
					beef, chain := walletThreeTransactionChain(t)
					root := chain[0].TxID().String()
					useWalletTestTransport(t, func(request *http.Request) (*http.Response, error) {
						raw, _ := io.ReadAll(request.Body)
						tx, err := transaction.NewTransactionFromBytes(raw)
						if err != nil {
							return nil, err
						}
						txid := tx.TxID().String()
						if from == 1 && txid == root {
							return arcBody("SEEN_ON_NETWORK", "")(txid), nil
						}
						return answer(txid), nil
					})
					broadcaster := txrelay.NewBroadcaster(
						txrelay.NewMempool(), txrelay.NewARCClient("http://no-double-spend.test", ""), slog.Default(),
					)
					if panics {
						broadcaster.SetObserver(func(*transaction.Transaction, []byte) { panic("observer test panic") })
					}
					services := NewAnvilServices(nil, nil, broadcaster)
					requested := []string{chain[2].TxID().String(), chain[1].TxID().String(), root}
					result, err := services.PostFromBEEF(withReconcileMark(context.Background()), beef, requested)
					if err != nil {
						t.Fatal(err)
					}
					for _, posted := range result[0].PostedBEEFResult.TxIDResults {
						if posted.DoubleSpend || len(posted.CompetingTxs) > 0 || posted.Result == wdk.PostedTxIDResultDoubleSpend {
							t.Fatalf("%s (from %d, panics %v): a result reports a double spend: %+v", name, from, panics, posted)
						}
					}
					for txid, agg := range result.Aggregated(requested) {
						if agg.Status == wdk.AggregatedPostedTxIDDoubleSpend || agg.DoubleSpendCount > 0 || len(agg.CompetingTxs) > 0 {
							t.Fatalf("%s (from %d, panics %v): the toolbox aggregates %s as a double spend: %+v",
								name, from, panics, txid, agg)
						}
					}
				})
			}
		}
	}
	tx, beef := walletTestTransaction(t)
	txid := tx.TxID().String()
	result, err := NewAnvilServices(nil, nil, nil).PostFromBEEF(context.Background(), beef, []string{txid})
	if err != nil {
		t.Fatal(err)
	}
	if agg := result.Aggregated([]string{txid})[txid]; agg.Status == wdk.AggregatedPostedTxIDDoubleSpend || agg.DoubleSpendCount > 0 {
		t.Fatalf("no broadcaster: aggregated as a double spend: %+v", agg)
	}
}

// arcBody answers an ARC submit for txid with status, and extra JSON fields.
func arcBody(status, extra string) func(txid string) *http.Response {
	return func(txid string) *http.Response {
		return httpResponse(http.StatusOK, `{"txid":"`+txid+`","txStatus":"`+status+`"`+extra+`}`)
	}
}
