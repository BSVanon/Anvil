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
