package spendwatch

import (
	"context"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/logquiet"
	"github.com/BSVanon/Anvil/internal/txsource"
)

// TestCheckDetailedFreshWalksPastTheCache: once CheckDetailed holds a
// verified answer it answers from the cache; CheckDetailedFresh asks the
// providers again and its answer is not a cached one.
func TestCheckDetailedFreshWalksPastTheCache(t *testing.T) {
	source, _, transactions := detailedTransactions()
	txid := source.TxID().String()
	outpoint := txid + "_0"
	var providerCalls, sourceCalls atomic.Int64
	providers := detailedProviders(t, txid, map[string]stubAnswer{
		txsource.WhatsOnChain: answerUnspent,
		txsource.Bitails:      answerUnspent,
	}, &providerCalls, txsource.WhatsOnChain, txsource.Bitails)
	w := New(Config{
		RequestGap: time.Nanosecond, Providers: providers, Verifier: ScriptVerifier(transactions),
		Source: minedSource(source, &sourceCalls),
	})
	for i := 0; i < 2; i++ {
		if got, err := w.CheckDetailed(t.Context(), outpoint); err != nil || got.Status != StatusUnspent {
			t.Fatalf("CheckDetailed %d = %+v, %v", i, got, err)
		}
	}
	if providerCalls.Load() != 2 {
		t.Fatalf("provider calls %d, want the second check answered from the cache", providerCalls.Load())
	}
	got, err := w.CheckDetailedFresh(t.Context(), outpoint)
	if err != nil || got.Status != StatusUnspent || got.Cached {
		t.Fatalf("CheckDetailedFresh = %+v, %v", got, err)
	}
	if providerCalls.Load() != 4 || sourceCalls.Load() != 2 {
		t.Fatalf("provider calls %d, source calls %d: the fresh check must walk again", providerCalls.Load(), sourceCalls.Load())
	}
}

// TestUnverifiableClaimIsQuietForAQuietCaller: a claimed spend that does
// not verify is still counted for a log-quiet caller (internal/logquiet),
// but its line, which names the outpoint, is not a warning and spends no
// warning slot: the next unmarked caller's claim is warned.
func TestUnverifiableClaimIsQuietForAQuietCaller(t *testing.T) {
	forged := strings.Repeat("e", 64)
	stub := newProviderStub(t).set(txsource.WhatsOnChain, answerSpentBy(forged))
	log := &warnLog{}
	w := New(Config{
		RequestGap: time.Millisecond, Logger: slog.New(log),
		Verifier: ScriptVerifier(resolveTxSource{}), Providers: stub.providers(t, txsource.WhatsOnChain),
	})
	quiet := logquiet.With(context.Background())
	for i := 0; i < 2; i++ {
		if spent, _, err := w.Check(quiet, fakeOutpoint(i)); spent || err == nil {
			t.Fatalf("check %d: spent=%v err=%v", i, spent, err)
		}
	}
	if n := w.UnverifiableSpentClaims(); n != 2 || len(log.warnings()) != 0 {
		t.Fatalf("unverifiable %d, warnings %v: a quiet caller's claims are counted, not warned", n, log.warnings())
	}
	if spent, _, err := w.Check(context.Background(), fakeOutpoint(2)); spent || err == nil {
		t.Fatalf("unmarked check: spent=%v err=%v", spent, err)
	}
	if got := log.warnings(); len(got) != 1 || got[0] != txsource.WhatsOnChain {
		t.Fatalf("warnings %v, want one for the unmarked caller", got)
	}
}
