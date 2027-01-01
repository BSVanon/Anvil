package v3engine

import (
	"context"
	"errors"
	"fmt"

	declaredadmission "github.com/BSVanon/Anvil/internal/overlay/declared/admission"
	"github.com/BSVanon/Anvil/internal/overlay/overlayctx"
	anvilstorage "github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/BSVanon/Anvil/internal/sidecar"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

// go-overlay-services v1.3.1's engine.Submit runs verify, admission, spend
// marking, broadcast, onSteakReady, the commit and propagation without ever
// checking its context between them. The context reached the commit only
// through the storage and lookup-service methods the engine calls, and Anvil's
// return early once it is done. So a submit deadline that expired after
// MarkUTXOsAsSpent, or after one topic's InsertOutputs, left durable partial
// state behind a 504.
//
// detachedStorage and detachedLookup are the engine's views of Anvil's store
// and lookup services. Every storage call and every lookup-service
// notification runs under context.WithoutCancel(ctx): once the engine starts
// writing, a deadline or a client disconnect can no longer stop it part-way.
// What still checks the context is what runs before the first write
// (spv.Verify and the topic adapters' entry check) and the propagation after
// the commit, whose failure the engine only logs. WithoutCancel keeps the
// context's values, so the legacy shim's per-topic commit notifier
// (internal/overlay/overlayctx) still reaches the store.
//
// The one exception is a read for a request that only reads: a lookup or a
// GASP reply, whose handler marks its context overlayctx.ReadOnly. Such a
// read keeps the caller's context, so a lookup whose client has gone away
// stops hydrating at its next read rather than reading on for nobody. Reads
// stay detached otherwise, as the engine reads
// between the writes of a commit too (deleteUTXODeep's FindOutput, the merkle
// updates, GASP sync), and writes stay detached whatever the mark.
//
// Neither type embeds the interface it implements. A method added upstream
// fails to compile here instead of silently keeping the cancellable context.

// detachedStorage passes every call to inner with the context's cancellation
// and deadline removed, but for the reads of a request marked
// overlayctx.ReadOnly. Anvil code that holds the store itself, outside the
// engine, still has its context honored.
type detachedStorage struct {
	inner      engine.Storage
	coord      *intentCoordinator
	completion *owedCompletion
	beefCaps   map[string]uint64
	sidecars   *sidecar.Registry
}

var _ engine.Storage = detachedStorage{}

// reading is the context a storage read runs under: ctx itself when it is a
// read-only request's (overlayctx.ReadOnly), ctx without its cancellation
// otherwise.
func reading(ctx context.Context) context.Context {
	if overlayctx.IsReadOnly(ctx) {
		return ctx
	}
	return context.WithoutCancel(ctx)
}

// InsertOutputs implements engine.Storage without cancellation.
func (s detachedStorage) InsertOutputs(ctx context.Context, topic string, txid *chainhash.Hash, outputs []uint32, outpointsConsumed []*transaction.Outpoint, beef *transaction.Beef, ancillaryTxids []*chainhash.Hash) error {
	defer s.submitPanic(ctx, txid)
	if err := s.enforceFinalBEEFCaps(ctx, topic, beef); err != nil {
		return s.submitError(ctx, err, txid)
	}
	err := s.inner.InsertOutputs(context.WithoutCancel(ctx), topic, txid, outputs, outpointsConsumed, beef, ancillaryTxids)
	return s.submitError(ctx, err, txid)
}

func (s detachedStorage) enforceFinalBEEFCaps(ctx context.Context, topic string, beef *transaction.Beef) error {
	if beef == nil || len(s.beefCaps) == 0 {
		return nil
	}
	topics, shared := declaredadmission.MatchedBEEFCapTopics(ctx)
	if !shared {
		topics = []string{topic}
	}
	maximum := uint64(0)
	for _, candidate := range topics {
		if cap, ok := s.beefCaps[candidate]; ok && (maximum == 0 || cap < maximum) {
			maximum = cap
		}
	}
	if maximum == 0 {
		return nil
	}
	stored, err := anvilstorage.StorableBEEFBytes(beef, nil)
	if err != nil {
		return fmt.Errorf("v3engine: serialize final stored BEEF: %w", err)
	}
	if uint64(len(stored)) > maximum {
		return ErrTopicTxBEEFTooLarge
	}
	return nil
}

// FindOutput implements engine.Storage as a read (see reading). The commit
// calls it from deleteUTXODeep.
func (s detachedStorage) FindOutput(ctx context.Context, outpoint *transaction.Outpoint, topic *string, spent *bool, includeBEEF bool) (*engine.Output, error) {
	defer s.outpointPanic(ctx, outpoint)
	// The pinned engine's graph provider hydrates topic-scoped outputs
	// without a spent selector. Submit's history reads do not load BEEF.
	// The SDK can resolve a dependency from this BEEF without a storage read
	// for the target outpoint. Identity node callers must apply
	// checkGASPIdentityNode to the returned node before serving it.
	if topic != nil && *topic == identityGASPTopic && spent == nil && includeBEEF {
		if err := checkGASPIdentityRoot(reading(ctx), s, outpoint); err != nil {
			return nil, err
		}
	}
	output, err := s.inner.FindOutput(reading(ctx), outpoint, topic, spent, includeBEEF)
	return output, s.outpointError(ctx, err, outpoint)
}

// FindOutputs implements engine.Storage as a read (see reading).
func (s detachedStorage) FindOutputs(ctx context.Context, outpoints []*transaction.Outpoint, topic string, spent *bool, includeBEEF bool) ([]*engine.Output, error) {
	defer s.activePanic(ctx, topic, outpoints...)
	outputs, err := s.inner.FindOutputs(reading(ctx), outpoints, topic, spent, includeBEEF)
	return outputs, s.outpointError(ctx, err, outpoints...)
}

// FindOutputsForTransaction implements engine.Storage as a read (see
// reading).
func (s detachedStorage) FindOutputsForTransaction(ctx context.Context, txid *chainhash.Hash, includeBEEF bool) ([]*engine.Output, error) {
	return s.inner.FindOutputsForTransaction(reading(ctx), txid, includeBEEF)
}

// FindUTXOsForTopic implements engine.Storage as a read (see reading).
func (s detachedStorage) FindUTXOsForTopic(ctx context.Context, topic string, since float64, limit uint32, includeBEEF bool) ([]*engine.Output, error) {
	return s.inner.FindUTXOsForTopic(reading(ctx), topic, since, limit, includeBEEF)
}

// DeleteOutput implements engine.Storage without cancellation.
func (s detachedStorage) DeleteOutput(ctx context.Context, outpoint *transaction.Outpoint, topic string) error {
	defer s.outpointPanic(ctx, outpoint)
	err := s.inner.DeleteOutput(context.WithoutCancel(ctx), outpoint, topic)
	return s.outpointError(ctx, err, outpoint)
}

// MarkUTXOsAsSpent implements engine.Storage without cancellation.
func (s detachedStorage) MarkUTXOsAsSpent(ctx context.Context, outpoints []*transaction.Outpoint, topic string, spendTxid *chainhash.Hash) error {
	defer s.submitPanic(ctx, spendTxid)
	err := s.inner.MarkUTXOsAsSpent(context.WithoutCancel(ctx), outpoints, topic, spendTxid)
	return s.submitError(ctx, err, spendTxid)
}

// UpdateConsumedBy implements engine.Storage without cancellation.
func (s detachedStorage) UpdateConsumedBy(ctx context.Context, outpoint *transaction.Outpoint, topic string, consumedBy []*transaction.Outpoint) error {
	defer s.outpointPanic(ctx, outpoint)
	err := s.inner.UpdateConsumedBy(context.WithoutCancel(ctx), outpoint, topic, consumedBy)
	return s.outpointError(ctx, err, outpoint)
}

// UpdateTransactionBEEF implements engine.Storage without cancellation.
func (s detachedStorage) UpdateTransactionBEEF(ctx context.Context, txid *chainhash.Hash, beef *transaction.Beef) error {
	defer s.submitPanic(ctx, txid)
	err := s.inner.UpdateTransactionBEEF(context.WithoutCancel(ctx), txid, beef)
	return s.submitError(ctx, err, txid)
}

// UpdateOutputBlockHeight implements engine.Storage without cancellation.
func (s detachedStorage) UpdateOutputBlockHeight(ctx context.Context, outpoint *transaction.Outpoint, topic string, blockHeight uint32, blockIndex uint64) error {
	return s.inner.UpdateOutputBlockHeight(context.WithoutCancel(ctx), outpoint, topic, blockHeight, blockIndex)
}

// InsertAppliedTransaction implements engine.Storage without cancellation.
func (s detachedStorage) InsertAppliedTransaction(ctx context.Context, tx *overlay.AppliedTransaction) error {
	if tx != nil {
		defer s.submitPanic(ctx, tx.Txid)
	}
	err := s.inner.InsertAppliedTransaction(context.WithoutCancel(ctx), tx)
	if tx == nil {
		return err
	}
	if err == nil {
		noteSpentTopicCommitted(ctx, tx.Topic)
	}
	return s.submitError(ctx, err, tx.Txid)
}

// DoesAppliedTransactionExist implements engine.Storage as a read (see
// reading).
func (s detachedStorage) DoesAppliedTransactionExist(ctx context.Context, tx *overlay.AppliedTransaction) (bool, error) {
	if tx != nil {
		defer s.submitPanic(ctx, tx.Txid)
	}
	exists, err := s.inner.DoesAppliedTransactionExist(reading(ctx), tx)
	if tx == nil {
		return exists, err
	}
	if exists && err == nil {
		err = declaredadmission.CompleteSubmitFilter(ctx, tx.Topic)
	}
	return exists, s.submitError(ctx, err, tx.Txid)
}

func (s detachedStorage) submitError(ctx context.Context, err error, txids ...*chainhash.Hash) error {
	return err
}

func (s detachedStorage) outpointError(ctx context.Context, err error, outpoints ...*transaction.Outpoint) error {
	return err
}

func (s detachedStorage) submitPanic(ctx context.Context, txids ...*chainhash.Hash) {
	if recovered := recover(); recovered != nil {
		panic(recovered)
	}
}

func (s detachedStorage) outpointPanic(ctx context.Context, outpoints ...*transaction.Outpoint) {
	if recovered := recover(); recovered != nil {
		panic(recovered)
	}
}

func (s detachedStorage) activePanic(ctx context.Context, topic string, outpoints ...*transaction.Outpoint) {
	if recovered := recover(); recovered != nil {
		panic(recovered)
	}
}

// UpdateLastInteraction implements engine.Storage without cancellation.
func (s detachedStorage) UpdateLastInteraction(ctx context.Context, host, topic string, since float64) error {
	return s.inner.UpdateLastInteraction(context.WithoutCancel(ctx), host, topic, since)
}

// GetLastInteraction implements engine.Storage as a read (see reading).
func (s detachedStorage) GetLastInteraction(ctx context.Context, host, topic string) (float64, error) {
	return s.inner.GetLastInteraction(reading(ctx), host, topic)
}

// FindOutpointsByMerkleState implements engine.Storage as a read (see
// reading).
func (s detachedStorage) FindOutpointsByMerkleState(ctx context.Context, topic string, state engine.MerkleState, limit uint32) ([]*transaction.Outpoint, error) {
	return s.inner.FindOutpointsByMerkleState(reading(ctx), topic, state, limit)
}

// ReconcileMerkleRoot implements engine.Storage without cancellation.
func (s detachedStorage) ReconcileMerkleRoot(ctx context.Context, topic string, blockHeight uint32, merkleRoot *chainhash.Hash) error {
	return s.inner.ReconcileMerkleRoot(context.WithoutCancel(ctx), topic, blockHeight, merkleRoot)
}

// LoadAncillaryBeef implements engine.Storage as a read (see reading).
func (s detachedStorage) LoadAncillaryBeef(ctx context.Context, output *engine.Output) error {
	return s.inner.LoadAncillaryBeef(reading(ctx), output)
}

func (s detachedStorage) GASPNodeSize(ctx context.Context, txid *chainhash.Hash) (int64, int64, error) {
	sizer, ok := s.inner.(gaspNodeSizer)
	if !ok {
		return 0, 0, errors.New("GASP node size metadata unavailable")
	}
	return sizer.GASPNodeSize(reading(ctx), txid)
}

// detachedLookup lets the engine finish commit notifications after a client
// disconnects. Lookups and owed replay keep their cancellation.
type detachedLookup struct {
	inner engine.LookupService
}

var _ engine.LookupService = detachedLookup{}

func lookupNotificationContext(ctx context.Context) context.Context {
	if ctx.Value(owedReplayKey{}) != nil {
		return ctx
	}
	return context.WithoutCancel(ctx)
}

func (l detachedLookup) OutputAdmittedByTopic(ctx context.Context, payload *engine.OutputAdmittedByTopic) error {
	return l.inner.OutputAdmittedByTopic(lookupNotificationContext(ctx), payload)
}

func (l detachedLookup) OutputSpent(ctx context.Context, payload *engine.OutputSpent) error {
	return l.inner.OutputSpent(lookupNotificationContext(ctx), payload)
}

func (l detachedLookup) OutputNoLongerRetainedInHistory(ctx context.Context, outpoint *transaction.Outpoint, topic string) error {
	return l.inner.OutputNoLongerRetainedInHistory(lookupNotificationContext(ctx), outpoint, topic)
}

// OutputEvicted implements engine.LookupService without cancellation.
func (l detachedLookup) OutputEvicted(ctx context.Context, outpoint *transaction.Outpoint) error {
	return l.inner.OutputEvicted(context.WithoutCancel(ctx), outpoint)
}

// OutputBlockHeightUpdated implements engine.LookupService without
// cancellation.
func (l detachedLookup) OutputBlockHeightUpdated(ctx context.Context, txid *chainhash.Hash, blockHeight uint32, blockIndex uint64) error {
	return l.inner.OutputBlockHeightUpdated(context.WithoutCancel(ctx), txid, blockHeight, blockIndex)
}

// Lookup implements engine.LookupService with the caller's context.
func (l detachedLookup) Lookup(ctx context.Context, question *lookup.LookupQuestion) (*lookup.LookupAnswer, error) {
	return l.inner.Lookup(ctx, question)
}

// GetDocumentation implements engine.LookupService.
func (l detachedLookup) GetDocumentation() string { return l.inner.GetDocumentation() }

// GetMetaData implements engine.LookupService.
func (l detachedLookup) GetMetaData() *overlay.MetaData { return l.inner.GetMetaData() }
