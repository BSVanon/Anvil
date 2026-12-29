package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/BSVanon/Anvil/internal/content"
	"github.com/BSVanon/Anvil/internal/ordtrack"
	"github.com/BSVanon/Anvil/internal/ordtrack/ordtracktest"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

// panickyFetcher is chainFetcher with FetchBEEF panicking for the txids
// marked, as a provider proof node with no hash once made the proof
// conversion panic: MerklePath.Bytes dereferencing a nil hash.
type panickyFetcher struct {
	*chainFetcher
	mu     sync.Mutex
	panics map[string]bool
	calls  map[string]int
}

func newPanickyFetcher(store *ordtracktest.Store, txids ...string) *panickyFetcher {
	f := &panickyFetcher{chainFetcher: &chainFetcher{store: store}, panics: map[string]bool{}, calls: map[string]int{}}
	for _, txid := range txids {
		f.panics[txid] = true
	}
	return f
}

func (f *panickyFetcher) FetchBEEF(txid string) ([]byte, string, error) {
	f.mu.Lock()
	f.calls[txid]++
	panics := f.panics[txid]
	f.mu.Unlock()
	if panics {
		transaction.NewMerklePath(1, [][]*transaction.PathElement{{{Offset: 0}}}).Bytes()
	}
	return f.chainFetcher.FetchBEEF(txid)
}

func (f *panickyFetcher) set(txid string, panics bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.panics[txid] = panics
}

func (f *panickyFetcher) callsFor(txid string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[txid]
}

// A panic inside the proof fetch is that txid's failed fetch, logged with
// its stack: Status reports the tx known but not proven mined, Tx returns
// it without a proof, and once the fetch stops panicking the same txid is
// proven mined.
func TestTrackSourceRecoversAFetchPanic(t *testing.T) {
	w, chain, store := ordtracktest.NewWallet(t), ordtracktest.NewChain(), ordtracktest.NewStore()
	mined := w.Fund(ordtracktest.Out{Sats: 1})
	chain.Mine(mined)
	store.Add(mined)
	txid := mined.TxID().String()
	fetcher := newPanickyFetcher(store, txid)
	var logs syncBuffer
	src := &trackSource{
		proofs: proofMap{}, fetcher: fetcher, headers: chain, logger: slog.New(slog.NewTextHandler(&logs, nil)),
		rawTx: func(ctx context.Context, txid string) ([]byte, error) {
			tx, err := store.Tx(ctx, txid)
			if err != nil {
				return nil, err
			}
			return tx.Bytes(), nil
		},
	}
	ctx := context.Background()

	if st, err := src.Status(ctx, txid); err != nil || st != (ordtrack.Status{Known: true}) {
		t.Fatalf("status after a panicking fetch: %+v %v, want known, not proven mined", st, err)
	}
	if tx, err := src.Tx(ctx, txid); err != nil || tx.TxID().String() != txid || tx.MerklePath != nil {
		t.Fatalf("tx after a panicking fetch: %v, path %v; want the tx without a proof", err, tx != nil && tx.MerklePath != nil)
	}
	if n := fetcher.callsFor(txid); n != 2 {
		t.Fatalf("FetchBEEF called %d times, want 2 (Status, then Tx)", n)
	}
	out := logs.String()
	if strings.Count(out, "fetching a transaction's proof panicked") != 2 {
		t.Fatalf("want one panic line per call, got:\n%s", out)
	}
	for _, want := range []string{"level=ERROR", "panic_type=runtime.errorString", "stack=", "runtime/debug.Stack"} {
		if !strings.Contains(out, want) {
			t.Fatalf("panic log lacks %q:\n%s", want, out)
		}
	}
	for _, leak := range []string{txid, "nil pointer dereference"} {
		if strings.Contains(out, leak) {
			t.Fatalf("panic log carries %q:\n%s", leak, out)
		}
	}

	fetcher.set(txid, false)
	if st, err := src.Status(ctx, txid); err != nil || !st.Mined || st.Height != mined.MerklePath.BlockHeight {
		t.Fatalf("status once the fetch works: %+v %v, want proven mined", st, err)
	}
}

// The tracker's loop outlives a panicking proof fetch. Origins due a try
// are confirmed in sorted order, so the first one's fetch panics before the
// second is looked at. The panic is logged with its type and stack, never its value or the txid, through the
// node's default logger (startTracking gives trackSource no logger of its
// own), the first origin is left to be tried again, the second is
// confirmed, and the loop then still follows a token broadcast, which
// reaches it through the spend watch's queue.
func TestTrackingLoopSurvivesAFetchPanic(t *testing.T) {
	var logs syncBuffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })

	n := newTrackingNode(t)
	first, second := n.mint("a"), n.mint("b")
	if op(second, 0) < op(first, 0) {
		first, second = second, first
	}
	fetcher := newPanickyFetcher(n.store, first.TxID().String())
	n.deps.fetcher = fetcher
	n.cfg.Content.TrackOrigins = []string{op(first, 0), op(second, 0)}
	tr, _ := n.start()
	if tr == nil {
		t.Fatal("tracking did not start")
	}
	waitFor(t, "the origin after the panicking one to be confirmed", func() bool {
		got, _, _, err := tr.ResolveVersion(op(second, 0), 0)
		return err == nil && got == op(second, 0)
	})
	if fetcher.callsFor(first.TxID().String()) == 0 {
		t.Fatal("the first origin's proof was never fetched, so nothing panicked")
	}
	if _, _, _, err := tr.ResolveVersion(op(first, 0), 0); !errors.Is(err, content.ErrNotTracked) {
		t.Fatalf("the origin whose fetch panicked: %v, want it not confirmed yet", err)
	}
	out := logs.String()
	for _, want := range []string{"fetching a transaction's proof panicked", "panic_type=runtime.errorString", "stack="} {
		if !strings.Contains(out, want) {
			t.Fatalf("default log lacks %q:\n%s", want, out)
		}
	}
	for _, leak := range []string{first.TxID().String(), "nil pointer dereference"} {
		if strings.Contains(out, leak) {
			t.Fatalf("default log carries %q:\n%s", leak, out)
		}
	}

	v1 := n.move(second, 0, n.inscribed("v1"))
	if rec := n.do(http.MethodPost, "/broadcast", ordtracktest.AtomicBEEF(t, v1), map[string]string{"Content-Type": "application/octet-stream", "X-Anvil-Auth": "test-token"}); rec.Code != http.StatusOK {
		t.Fatalf("token broadcast: %d %s", rec.Code, rec.Body.String())
	}
	waitFor(t, "the token broadcast to be followed", func() bool {
		latest, _, _, _ := tr.ResolveVersion(op(second, 0), -1)
		return latest == op(v1, 0)
	})
}
