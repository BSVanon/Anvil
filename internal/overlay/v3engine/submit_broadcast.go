package v3engine

import (
	"context"
	"sync"
	"sync/atomic"

	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

type submitBroadcastKey struct{}

type submitBroadcast struct {
	hasWork atomic.Bool
}

// The pinned engine invokes Broadcast without a context, using the subject
// pointer from its parsed BEEF. Keep the gate scoped to that instance so a
// separate submit of the same txid can make its own decision.
type submitBroadcaster struct {
	inner  transaction.Broadcaster
	active sync.Map // *transaction.Transaction -> *submitBroadcast
}

func (b *submitBroadcaster) Broadcast(tx *transaction.Transaction) (*transaction.BroadcastSuccess, *transaction.BroadcastFailure) {
	if b.suppressed(tx) {
		return nil, nil // The engine checks only the failure result.
	}
	return b.inner.Broadcast(tx)
}

func (b *submitBroadcaster) BroadcastCtx(ctx context.Context, tx *transaction.Transaction) (*transaction.BroadcastSuccess, *transaction.BroadcastFailure) {
	if b.suppressed(tx) {
		return nil, nil
	}
	return b.inner.BroadcastCtx(ctx, tx)
}

func (b *submitBroadcaster) suppressed(tx *transaction.Transaction) bool {
	attempt, ok := b.active.Load(tx)
	return ok && !attempt.(*submitBroadcast).hasWork.Load()
}

func (b *submitBroadcaster) begin(ctx context.Context, tx *transaction.Transaction) (context.Context, func()) {
	attempt := &submitBroadcast{}
	b.active.Store(tx, attempt)
	return context.WithValue(ctx, submitBroadcastKey{}, attempt), func() { b.active.Delete(tx) }
}

type broadcastTopicManager struct {
	engine.TopicManager
}

func (m broadcastTopicManager) IdentifyAdmissibleOutputs(ctx context.Context, beef *transaction.Beef, txid *chainhash.Hash, previous []uint32) (overlay.AdmittanceInstructions, error) {
	admit, err := m.TopicManager.IdentifyAdmissibleOutputs(ctx, beef, txid, previous)
	if err == nil && ctx != nil && (len(admit.OutputsToAdmit) != 0 || len(previous) != 0) {
		if attempt, ok := ctx.Value(submitBroadcastKey{}).(*submitBroadcast); ok {
			attempt.hasWork.Store(true)
		}
	}
	return admit, err
}

type admissionFilterStatus interface {
	HasAdmissionFilter() bool
	AdmissionPaused() bool
}

func (m broadcastTopicManager) HasAdmissionFilter() bool {
	status, ok := m.TopicManager.(admissionFilterStatus)
	return ok && status.HasAdmissionFilter()
}

func (m broadcastTopicManager) AdmissionPaused() bool {
	status, ok := m.TopicManager.(admissionFilterStatus)
	return ok && status.AdmissionPaused()
}

func (m broadcastTopicManager) AdmissionSnapshot(ctx context.Context) (context.Context, bool) {
	if snapshot, ok := m.TopicManager.(interface {
		AdmissionSnapshot(context.Context) (context.Context, bool)
	}); ok {
		return snapshot.AdmissionSnapshot(ctx)
	}
	return ctx, false
}
