package v3engine

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

type spentRecorder struct {
	mu  sync.Mutex
	got []string
}

func (r *spentRecorder) record(topic, txid string, vout uint32, spendingTxid string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.got = append(r.got, fmt.Sprintf("%s %s:%d by %s", topic, txid, vout, spendingTxid))
}

func (r *spentRecorder) events() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.got...)
}

func submitSpend(t *testing.T, se *stallingEngine, fx *commitFixture) {
	t.Helper()
	if _, err := Submit(context.Background(), se.eng, overlay.TaggedBEEF{Beef: fx.spendBEEF, Topics: commitTopics},
		engine.SubmitModeCurrent, nil); err != nil {
		t.Fatalf("submit the spend: %v", err)
	}
}

// A spend of an admitted output reports once, though the engine tells every
// lookup service of it; admitting an output and spending one nothing admitted
// report nothing.
func TestSpentOutputReportsOncePerRealSpend(t *testing.T) {
	var rec spentRecorder
	se := newStallingEngineQuota(t, nil, 0, func(cfg *Config) { cfg.spentOverride = rec.record })
	fx := newCommitFixture(t)

	// The spend's input was never admitted anywhere: an unrelated spend.
	submitSpend(t, se, fx)
	if got := rec.events(); len(got) != 0 {
		t.Fatalf("an unrelated spend reported: %v", got)
	}

	se = newStallingEngineQuota(t, nil, 0, func(cfg *Config) { cfg.spentOverride = rec.record })
	admitOffer(t, se.eng, fx)
	if got := rec.events(); len(got) != 0 {
		t.Fatalf("an admission reported a spend: %v", got)
	}
	submitSpend(t, se, fx)
	want := fmt.Sprintf("%s %s:0 by %s", commitDeclaredTopic, fx.offer.TxID().String(), fx.spend.TxID().String())
	if got := rec.events(); len(got) != 1 || got[0] != want {
		t.Fatalf("the spend of an admitted output reported %v, want exactly [%s]", got, want)
	}
}

// Without a side-car registry nothing is wired, and the engine runs as before.
func TestSpentOutputWithoutSidecarsReportsNothing(t *testing.T) {
	se := newStallingEngine(t)
	fx := newCommitFixture(t)
	admitOffer(t, se.eng, fx)
	submitSpend(t, se, fx)
	assertSpendCommitted(t, se, fx)
	if spentEventFor("ls_ship", &Config{}) != nil || spentEventFor("ls_slap", &Config{}) != nil {
		t.Fatal("a reporter exists with no side-car registry")
	}
}

type failOnceBroadcaster struct{ calls atomic.Int32 }

func (b *failOnceBroadcaster) Broadcast(tx *transaction.Transaction) (*transaction.BroadcastSuccess, *transaction.BroadcastFailure) {
	if b.calls.Add(1) == 1 {
		return nil, &transaction.BroadcastFailure{Code: "500", Description: "double spend"}
	}
	return &transaction.BroadcastSuccess{Txid: tx.TxID().String()}, nil
}

func (b *failOnceBroadcaster) BroadcastCtx(_ context.Context, tx *transaction.Transaction) (*transaction.BroadcastSuccess, *transaction.BroadcastFailure) {
	return b.Broadcast(tx)
}

// The engine tells lookup services of a spend before it broadcasts and commits.
// A submit whose broadcast fails reports nothing, the retry that commits
// reports exactly once, and submitting the committed transaction again is a
// duplicate the engine skips: it reports nothing new.
func TestSpentReportedOnlyWhenTheSubmitCommits(t *testing.T) {
	var rec spentRecorder
	broadcaster := &failOnceBroadcaster{}
	broadcaster.calls.Store(1) // the offer's broadcast succeeds
	se := newStallingEngineQuota(t, broadcaster, 0, func(cfg *Config) { cfg.spentOverride = rec.record })
	fx := newCommitFixture(t)
	admitOffer(t, se.eng, fx)
	broadcaster.calls.Store(0)

	_, err := Submit(context.Background(), se.eng, overlay.TaggedBEEF{Beef: fx.spendBEEF, Topics: commitTopics}, engine.SubmitModeCurrent, nil)
	if err == nil {
		t.Fatal("the spend's broadcast was meant to fail")
	}
	if got := rec.events(); len(got) != 0 {
		t.Fatalf("a failed submit (%v) reported %v", err, got)
	}
	submitSpend(t, se, fx)
	want := fmt.Sprintf("%s %s:0 by %s", commitDeclaredTopic, fx.offer.TxID().String(), fx.spend.TxID().String())
	if got := rec.events(); len(got) != 1 || got[0] != want {
		t.Fatalf("the committing retry reported %v, want exactly [%s]", got, want)
	}
	submitSpend(t, se, fx)
	if got := rec.events(); len(got) != 1 {
		t.Fatalf("resubmitting the committed transaction reported again: %v", got)
	}
}

// A commit that fails after the broadcast drops its notices too. The engine has
// already deleted the spent input, so the retry finds nothing to report: that
// spend is not in the feed. This pins the drop; the overlay lost the output.
func TestSpentNotReportedWhenTheCommitFails(t *testing.T) {
	var rec spentRecorder
	se := newStallingEngineQuota(t, nil, 0, func(cfg *Config) { cfg.spentOverride = rec.record })
	fx := newCommitFixture(t)
	admitOffer(t, se.eng, fx)
	se.stall.failNextInsert()
	_, err := Submit(context.Background(), se.eng, overlay.TaggedBEEF{Beef: fx.spendBEEF, Topics: commitTopics}, engine.SubmitModeCurrent, nil)
	if err == nil {
		t.Fatal("the commit was meant to fail")
	}
	if got := rec.events(); len(got) != 0 {
		t.Fatalf("a failed commit reported %v", got)
	}
}
