package wallet

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/spendwatch"
	"github.com/BSVanon/Anvil/internal/txsource"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

// TestReconcileCycleLogsNoTxidAtInfoOrWarn is R-I: a cycle whose spend check
// meets a provider's claimed spend that does not verify, through a real spend
// watcher, puts no txid or outpoint into an info or warn line. Called by
// anything else, the same claim is a warning naming the outpoint.
func TestReconcileCycleLogsNoTxidAtInfoOrWarn(t *testing.T) {
	logs := &lockedBuffer{}
	logger := slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelInfo}))
	previous := slog.Default()
	slog.SetDefault(logger)
	t.Cleanup(func() { slog.SetDefault(previous) })

	forged := strings.Repeat("e", 64)
	var asked atomic.Int64
	useWalletTestTransport(t, func(*http.Request) (*http.Response, error) {
		asked.Add(1)
		return httpResponse(http.StatusOK, `{"txid":"`+forged+`","vin":0,"status":"confirmed"}`), nil
	})
	providers, err := txsource.NewProviders([]string{txsource.WhatsOnChain},
		txsource.URLOverrides{WhatsOnChain: "http://woc.invalid"}, logger)
	if err != nil {
		t.Fatal(err)
	}
	source := sweepSource(7000)
	watcher := spendwatch.New(spendwatch.Config{
		RequestGap: time.Nanosecond, Logger: logger, Providers: providers,
		Verifier: func(context.Context, string, string) (int, error) { return 0, errors.New("does not verify") },
		Source: func(context.Context, string) (*transaction.Transaction, spendwatch.SourceStatus, error) {
			return source, spendwatch.SourceMined, nil
		},
	})

	h := newReconcileHarness(t, ReconcileConfig{})
	h.r = newReconciler(h.store, h.svc, watcher, ReconcileConfig{MinAge: time.Nanosecond}, &reconcileLineCounter{}, logger)
	h.r.pace = 0
	h.addPending(h.spendTx(outpoint{txid: source.TxID().String()}), wdk.TxStatusUnproven)
	h.r.cycle(context.Background())
	if asked.Load() == 0 || watcher.UnverifiableSpentClaims() == 0 {
		t.Fatalf("the claimed spend was not met: %d asks, %d unverifiable", asked.Load(), watcher.UnverifiableSpentClaims())
	}
	if !strings.Contains(logs.String(), "wallet reconcile cycle") {
		t.Fatal("no cycle line logged")
	}
	requireNo64Hex(t, logs.String())

	// The same claim met by an unmarked caller is a warning naming it.
	other := source.TxID().String() + "_0"
	if _, err := watcher.CheckDetailedFresh(context.Background(), other); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(logs.String(), source.TxID().String()) {
		t.Fatal("an unmarked caller's unverifiable claim is not warned")
	}
}

// TestReconcileRepostLogsNoTxidAtInfoOrWarn: a cycle whose sweep re-post is
// accepted (the local admit line), refused (the refusal warning) or left
// unclear (the admit line and the waiting warning) puts no txid into a line
// at info or above, and neither does a post that panics on the reconciler's
// context. An unmarked refusal uses a fixed warning.
func TestReconcileRepostLogsNoTxidAtInfoOrWarn(t *testing.T) {
	for _, status := range []string{"SEEN_ON_NETWORK", "REJECTED", "STORED"} {
		t.Run(status, func(t *testing.T) {
			logs := &lockedBuffer{}
			previous := slog.Default()
			slog.SetDefault(slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelInfo})))
			t.Cleanup(func() { slog.SetDefault(previous) })

			// Built after the default logger is set, so the broadcaster, its
			// ARC client, the services and the reconciler all log to logs.
			svc, network := tmpServicesWithARC(t)
			network.status = status
			h := newReconcileHarnessOn(t, ReconcileConfig{}, svc)
			source := sweepSource(7100)
			h.spends.unspent(outpoint{txid: source.TxID().String()}.key())
			sweep := h.addSweep(source)
			h.r.cycle(context.Background())
			if network.posts(sweep) != 1 || !strings.Contains(logs.String(), "wallet reconcile cycle") {
				t.Fatalf("the cycle did not re-post the sweep: %d walks", network.posts(sweep))
			}
			svc.runWalletPost(withReconcileMark(context.Background()), sweep, func() wdk.PostedTxID { panic("post exploded") })
			if !strings.Contains(logs.String(), "post panicked") {
				t.Fatal("the quiet post's panic was not logged")
			}
			requireNo64Hex(t, logs.String())

			h.store.mu.Lock()
			raw := h.store.known[sweep].RawTx
			h.store.mu.Unlock()
			tx, err := transaction.NewTransactionFromBytes(raw)
			if err != nil {
				t.Fatal(err)
			}
			svc.runWalletPost(context.Background(), sweep, func() wdk.PostedTxID {
				return svc.postWalletTransaction(context.Background(), sweep, tx)
			})
			if network.posts(sweep) != 2 {
				t.Fatalf("unmarked post did not reach the broadcaster: %d walks", network.posts(sweep))
			}
			if status == "REJECTED" {
				if !strings.Contains(logs.String(), "wallet transaction refused by broadcaster") {
					t.Fatalf("unmarked refusal warning missing:\n%s", logs.String())
				}
				requireNo64Hex(t, logs.String())
			} else if !strings.Contains(logs.String(), sweep) {
				t.Fatalf("unmarked broadcaster log for %s did not name the transaction:\n%s", status, logs.String())
			}
		})
	}
}
