package v3engine

import (
	"context"
	"slices"
	"sync"

	"github.com/bsv-blockchain/go-overlay-discovery-services/pkg/ship"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
)

// spentEvent reports one spent output of an admitted topic: the topic, the
// spent outpoint and the spending transaction.
type spentEvent func(topic, txid string, vout uint32, spendingTxid string)

// spentEventFor returns the reporter for the lookup service called name. The
// engine tells every lookup service about each spent output, so only the
// service that is always registered reports it: one spend, one event. It is
// nil when nothing can listen.
func spentEventFor(name string, cfg *Config) spentEvent {
	if name != ship.Service {
		return nil
	}
	if cfg.spentOverride != nil {
		return cfg.spentOverride
	}
	if cfg.Sidecars != nil {
		return cfg.Sidecars.RecordSpent
	}
	return nil
}

// spentBatch holds the spend notices of one submit. The engine tells lookup
// services of a spend before it broadcasts and commits (go-overlay-services
// v1.3.1 engine.go: markSpentAndNotify, broadcastIfNeeded, then
// commitAdmittedOutputs), so a notice is only a candidate until the submit
// returns success: release reports them then, and drops them on any failure.
// A retry of a failed submit therefore reports once, when it commits. A retry
// of a transaction already applied to a topic is skipped by the engine as a
// duplicate, so it makes no notice at all.
type spentBatch struct {
	mu        sync.Mutex
	notices   []spentNotice
	committed map[string]bool
	seen      map[spentNoticeKey]struct{}
}

type spentNoticeKey struct {
	topic, txid, spender string
	vout                 uint32
}

type spentNotice struct {
	topic  string
	report func()
}

type spentBatchKey struct{}

// withSpentBatch starts a batch for one submit. A submit nested in another
// reports through the outer submit's batch, so it gets none of its own.
func withSpentBatch(ctx context.Context) (context.Context, *spentBatch) {
	if _, nested := ctx.Value(spentBatchKey{}).(*spentBatch); nested {
		return ctx, nil
	}
	batch := &spentBatch{committed: make(map[string]bool), seen: make(map[spentNoticeKey]struct{})}
	return context.WithValue(ctx, spentBatchKey{}, batch), batch
}

// release reports the held notices when the submit returned normally with a
// nil final error. A submit that panicked has not returned, and its err is
// still nil, so only returned tells it apart: it reports nothing.
func (b *spentBatch) release(err error, returned bool) {
	if b == nil {
		return
	}
	b.mu.Lock()
	notices := b.notices
	b.notices = nil
	b.mu.Unlock()
	if err != nil || !returned {
		return
	}
	for _, notice := range notices {
		notice.report()
	}
}

// keepCommitted drops notices from topics that never reached the final
// write in a fenced attempt. A subsequent run gets a separate batch.
func (b *spentBatch) keepCommitted() {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.notices = slices.DeleteFunc(b.notices, func(notice spentNotice) bool {
		return !b.committed[notice.topic]
	})
}

func noteSpentTopicCommitted(ctx context.Context, topic string) {
	batch, _ := ctx.Value(spentBatchKey{}).(*spentBatch)
	if batch != nil {
		batch.mu.Lock()
		batch.committed[topic] = true
		batch.mu.Unlock()
	}
}

// noteSpent runs when the engine reports a spend: the output was stored for
// the topic, so a spend of an output no topic admitted never reaches a lookup
// service. It holds the notice in the submit's batch. A call outside a submit
// boundary has no batch and reports nothing.
func (c countingLookup) noteSpent(ctx context.Context, payload *engine.OutputSpent) {
	batch, _ := ctx.Value(spentBatchKey{}).(*spentBatch)
	if c.spent == nil || batch == nil || payload == nil || payload.Outpoint == nil || payload.SpendingTxid == nil {
		return
	}
	topic, txid, vout, spender := payload.Topic, payload.Outpoint.Txid.String(), payload.Outpoint.Index, payload.SpendingTxid.String()
	report := c.spent
	key := spentNoticeKey{topic, txid, spender, vout}
	batch.mu.Lock()
	defer batch.mu.Unlock()
	if _, seen := batch.seen[key]; seen {
		return
	}
	batch.seen[key] = struct{}{}
	batch.notices = append(batch.notices, spentNotice{topic, func() { report(topic, txid, vout, spender) }})
}
