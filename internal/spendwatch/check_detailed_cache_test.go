package spendwatch

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/txsource"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

func minedSource(source *transaction.Transaction, calls *atomic.Int64) SourceChecker {
	return func(context.Context, string) (*transaction.Transaction, SourceStatus, error) {
		calls.Add(1)
		return source, SourceMined, nil
	}
}

func TestCheckDetailedRejectsCheckUnspentCacheWithoutSourceProof(t *testing.T) {
	source, _, transactions := detailedTransactions()
	txid := source.TxID().String()
	outpoint := txid + "_0"

	t.Run("fresh source proof replaces Check answer", func(t *testing.T) {
		var providerCalls, sourceCalls atomic.Int64
		providers := detailedProviders(t, txid, map[string]stubAnswer{
			txsource.WhatsOnChain: answerUnspent,
			txsource.Bitails:      answerUnspent,
		}, &providerCalls, txsource.WhatsOnChain, txsource.Bitails)
		w := New(Config{
			RequestGap: time.Nanosecond, Providers: providers, Verifier: ScriptVerifier(transactions),
			Source: minedSource(source, &sourceCalls),
		})

		if spent, by, err := w.Check(t.Context(), outpoint); err != nil || spent || by != "" {
			t.Fatalf("Check = spent %v by %q err %v", spent, by, err)
		}
		got, err := w.CheckDetailed(t.Context(), outpoint)
		if err != nil || got.Status != StatusUnspent || got.Source != SourceMined || got.ProvidersAgreeing != 2 || got.Cached {
			t.Fatalf("detailed result = %+v err=%v, want fresh verified agreement", got, err)
		}
		if providerCalls.Load() != 4 || sourceCalls.Load() != 1 {
			t.Fatalf("provider calls=%d source calls=%d, want Check 2 plus fresh detailed 2 and one source check", providerCalls.Load(), sourceCalls.Load())
		}
	})

	t.Run("single provider remains unknown", func(t *testing.T) {
		var providerCalls, sourceCalls atomic.Int64
		providers := detailedProviders(t, txid, map[string]stubAnswer{
			txsource.WhatsOnChain: answerUnspent,
		}, &providerCalls, txsource.WhatsOnChain)
		w := New(Config{
			RequestGap: time.Nanosecond, Providers: providers, Verifier: ScriptVerifier(transactions),
			Source: minedSource(source, &sourceCalls),
		})

		if spent, by, err := w.Check(t.Context(), outpoint); err != nil || spent || by != "" {
			t.Fatalf("Check = spent %v by %q err %v, want one provider's unspent answer", spent, by, err)
		}
		got, err := w.CheckDetailed(t.Context(), outpoint)
		if err != nil || got.Status != StatusUnknown || got.Reason != ReasonNotEnoughProviders || got.Cached {
			t.Fatalf("detailed result = %+v err=%v, want fresh unknown/not_enough_providers", got, err)
		}
		if providerCalls.Load() != 2 || sourceCalls.Load() != 1 {
			t.Fatalf("provider calls=%d source calls=%d, want both paths to ask the provider and one source check", providerCalls.Load(), sourceCalls.Load())
		}
	})
}

func TestCheckDetailedRejectsPollUnspentCache(t *testing.T) {
	source, _, transactions := detailedTransactions()
	txid := source.TxID().String()
	outpoint := txid + "_0"
	var providerCalls, sourceCalls atomic.Int64
	providers := detailedProviders(t, txid, map[string]stubAnswer{
		txsource.WhatsOnChain: answerUnspent,
		txsource.Bitails:      answerUnspent,
	}, &providerCalls, txsource.WhatsOnChain, txsource.Bitails)
	w := New(Config{
		PollInterval: time.Hour, RequestGap: time.Nanosecond,
		Providers: providers, Verifier: ScriptVerifier(transactions), Source: minedSource(source, &sourceCalls),
	})
	if err := w.Watch(outpoint, "cache-seed"); err != nil {
		t.Fatal(err)
	}
	w.mu.Lock()
	w.watched[outpoint].due = time.Now()
	w.mu.Unlock()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		w.Run(ctx)
		close(done)
	}()
	waitFor(t, "poll cache seed", func() bool {
		w.mu.Lock()
		_, ok := w.cache[outpoint]
		w.mu.Unlock()
		return ok
	})
	cancel()
	<-done

	got, err := w.CheckDetailed(t.Context(), outpoint)
	if err != nil || got.Status != StatusUnspent || got.Source != SourceMined || got.ProvidersAgreeing != 2 || got.Cached {
		t.Fatalf("detailed result = %+v err=%v, want fresh verified agreement", got, err)
	}
	if providerCalls.Load() != 4 || sourceCalls.Load() != 1 {
		t.Fatalf("provider calls=%d source calls=%d, want poll 2 plus fresh detailed 2 and one source check", providerCalls.Load(), sourceCalls.Load())
	}
}

func TestCheckDetailedReusesDetailedUnspentCache(t *testing.T) {
	source, _, transactions := detailedTransactions()
	txid := source.TxID().String()
	var providerCalls, sourceCalls atomic.Int64
	providers := detailedProviders(t, txid, map[string]stubAnswer{
		txsource.WhatsOnChain: answerUnspent,
		txsource.Bitails:      answerUnspent,
	}, &providerCalls, txsource.WhatsOnChain, txsource.Bitails)
	w := New(Config{
		RequestGap: time.Nanosecond, Providers: providers, Verifier: ScriptVerifier(transactions),
		Source: minedSource(source, &sourceCalls),
	})
	first, err := w.CheckDetailed(t.Context(), txid+"_0")
	if err != nil || first.Status != StatusUnspent || first.Source != SourceMined || first.ProvidersAgreeing != 2 || first.Cached {
		t.Fatalf("first result = %+v err=%v", first, err)
	}
	providerCalls.Store(0)
	sourceCalls.Store(0)
	second, err := w.CheckDetailed(t.Context(), txid+"_0")
	if err != nil || second.Status != StatusUnspent || second.Source != SourceMined || second.ProvidersAgreeing != 2 || !second.Cached {
		t.Fatalf("cached result = %+v err=%v", second, err)
	}
	if providerCalls.Load() != 0 || sourceCalls.Load() != 0 {
		t.Fatalf("provider calls=%d source calls=%d, want cache-only answer", providerCalls.Load(), sourceCalls.Load())
	}
}

func TestCheckDetailedReusesCheckVerifiedSpendCache(t *testing.T) {
	source, spend, transactions := detailedTransactions()
	txid := source.TxID().String()
	var providerCalls atomic.Int64
	providers := detailedProviders(t, txid, map[string]stubAnswer{
		txsource.WhatsOnChain: answerSpentBy(spend.TxID().String()),
	}, &providerCalls, txsource.WhatsOnChain)
	w := New(Config{RequestGap: time.Nanosecond, Providers: providers, Verifier: ScriptVerifier(transactions)})
	if spent, by, err := w.Check(t.Context(), txid+"_0"); err != nil || !spent || by != spend.TxID().String() {
		t.Fatalf("Check = spent %v by %q err %v", spent, by, err)
	}
	got, err := w.CheckDetailed(t.Context(), txid+"_0")
	if err != nil || got.Status != StatusSpent || !got.Cached || got.SpentBy == nil || got.SpentBy.TxID != spend.TxID().String() || got.SpentBy.Vin != 0 || !got.SpentBy.Confirmed {
		t.Fatalf("detailed result = %+v err=%v, want cached verified spend", got, err)
	}
	if providerCalls.Load() != 1 {
		t.Fatalf("provider calls=%d, want only the Check lookup", providerCalls.Load())
	}
}
