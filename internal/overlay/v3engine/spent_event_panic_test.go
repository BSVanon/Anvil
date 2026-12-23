package v3engine

import (
	"context"
	"fmt"
	"testing"

	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

type panicBroadcaster struct{ on bool }

func (b *panicBroadcaster) Broadcast(tx *transaction.Transaction) (*transaction.BroadcastSuccess, *transaction.BroadcastFailure) {
	if b.on {
		panic("broadcaster panicked")
	}
	return &transaction.BroadcastSuccess{Txid: tx.TxID().String()}, nil
}

func (b *panicBroadcaster) BroadcastCtx(_ context.Context, tx *transaction.Transaction) (*transaction.BroadcastSuccess, *transaction.BroadcastFailure) {
	return b.Broadcast(tx)
}

// An engine panic leaves the submit's error nil, so the spend notices held
// for it must not be released: a panicked submit reports nothing, and the
// later submit that commits reports the spend exactly once.
func TestSpentNotReportedWhenTheSubmitPanics(t *testing.T) {
	var rec spentRecorder
	broadcaster := &panicBroadcaster{}
	se := newStallingEngineQuota(t, broadcaster, 0, func(cfg *Config) { cfg.spentOverride = rec.record })
	fx := newCommitFixture(t)
	admitOffer(t, se.eng, fx)

	broadcaster.on = true
	panicked := false
	func() {
		defer func() { panicked = recover() != nil }()
		_, _ = Submit(context.Background(), se.eng, overlay.TaggedBEEF{Beef: fx.spendBEEF, Topics: commitTopics}, engine.SubmitModeCurrent, nil)
	}()
	if !panicked {
		t.Fatal("the broadcaster was meant to panic through the submit")
	}
	if got := rec.events(); len(got) != 0 {
		t.Fatalf("a panicked submit reported %v", got)
	}

	broadcaster.on = false
	submitSpend(t, se, fx)
	want := fmt.Sprintf("%s %s:0 by %s", commitDeclaredTopic, fx.offer.TxID().String(), fx.spend.TxID().String())
	if got := rec.events(); len(got) != 1 || got[0] != want {
		t.Fatalf("the committing submit reported %v, want exactly [%s]", got, want)
	}
}
