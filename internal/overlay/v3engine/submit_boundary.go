package v3engine

import (
	"context"
	"errors"

	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

// fallbackIntentAttempts gives minimal canonical engines the same tokenized
// boundary. Production engines built by New use their attached coordinator;
// tests and library callers with a raw engine have no declared services to
// reconcile, but their concurrent attempts still share one uniqueness lock.
var fallbackIntentAttempts = newIntentCoordinator(nil, nil)

func beginSubmitAttempt(ctx context.Context, eng *engine.Engine) (context.Context, *intentCoordinator, error) {
	if eng == nil {
		return nil, nil, errAttemptBoundaryUnavailable
	}
	storage, ok := eng.Storage.(detachedStorage)
	if !ok || storage.coord == nil {
		attemptCtx, err := fallbackIntentAttempts.begin(ctx)
		return attemptCtx, fallbackIntentAttempts, err
	}
	attemptCtx, err := storage.coord.begin(ctx)
	return attemptCtx, storage.coord, err
}

// Submit is Anvil's sole boundary for a canonical engine Submit call.
func Submit(ctx context.Context, eng *engine.Engine, tagged overlay.TaggedBEEF, mode engine.SumbitMode, onSteakReady engine.OnSteakReady) (steak overlay.Steak, err error) {
	attemptCtx, coord, err := beginSubmitAttempt(ctx, eng)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, coord.finish(attemptCtx)) }()
	return eng.Submit(attemptCtx, tagged, mode, onSteakReady)
}

// SubmitParsedBeef is Anvil's sole boundary for a pre-parsed canonical submit.
func SubmitParsedBeef(ctx context.Context, eng *engine.Engine, beef *transaction.Beef, txid *chainhash.Hash, topics []string, atomicBeef, offChainValues []byte, mode engine.SumbitMode, onSteakReady engine.OnSteakReady) (steak overlay.Steak, err error) {
	attemptCtx, coord, err := beginSubmitAttempt(ctx, eng)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, coord.finish(attemptCtx)) }()
	return eng.SubmitParsedBeef(attemptCtx, beef, txid, topics, atomicBeef, offChainValues, mode, onSteakReady)
}

// StartGASPSync is the submit boundary for the GASP storage built internally
// by the pinned canonical engine.
func StartGASPSync(ctx context.Context, eng *engine.Engine) (err error) {
	attemptCtx, coord, err := beginSubmitAttempt(ctx, eng)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, coord.finish(attemptCtx)) }()
	return eng.StartGASPSync(attemptCtx)
}

// SyncAdvertisements is the submit boundary for advertisement transactions
// built and submitted internally by the pinned canonical engine.
func SyncAdvertisements(ctx context.Context, eng *engine.Engine) (err error) {
	attemptCtx, coord, err := beginSubmitAttempt(ctx, eng)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, coord.finish(attemptCtx)) }()
	return eng.SyncAdvertisements(attemptCtx)
}
