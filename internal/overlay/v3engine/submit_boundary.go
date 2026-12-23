package v3engine

import (
	"context"
	"errors"

	declaredadmission "github.com/BSVanon/Anvil/internal/overlay/declared/admission"
	"github.com/BSVanon/Anvil/internal/sidecar"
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
		if err == nil {
			attemptCtx = declaredadmission.WithNetworkCheckMemo(attemptCtx)
			attemptCtx = declaredadmission.WithBEEFCapMemo(attemptCtx)
		}
		return attemptCtx, fallbackIntentAttempts, err
	}
	attemptCtx, err := storage.coord.begin(ctx)
	if err == nil {
		attemptCtx = declaredadmission.WithNetworkCheckMemo(attemptCtx)
		attemptCtx = declaredadmission.WithBEEFCapMemo(attemptCtx)
	}
	return attemptCtx, storage.coord, err
}

// Submit is Anvil's sole boundary for a canonical engine Submit call.
func Submit(ctx context.Context, eng *engine.Engine, tagged overlay.TaggedBEEF, mode engine.SumbitMode, onSteakReady engine.OnSteakReady) (steak overlay.Steak, err error) {
	if ctx == nil {
		ctx = context.Background()
	}
	ctx = submitDecisionContext(ctx, eng, tagged.Topics)
	if declaredadmission.HasSubmitFilters(ctx) {
		beef, tx, txid, err := transaction.ParseBeef(tagged.Beef)
		if err != nil {
			return nil, err
		}
		if tx == nil {
			return nil, engine.ErrInvalidBeef
		}
		ctx = sidecar.WithAdmissionSubject(ctx, txid, nil, beef.Clone())
		return SubmitParsedBeef(ctx, eng, beef, txid, tagged.Topics, tagged.Beef, tagged.OffChainValues, mode, onSteakReady)
	}
	attemptCtx, coord, err := beginSubmitAttempt(ctx, eng)
	if err != nil {
		return nil, err
	}
	attemptCtx, spent := withSpentBatch(attemptCtx)
	returned := false // stays false when the engine panics, so a panic reports nothing
	defer func() {
		if errors.Is(err, ErrDeclaredStorageFull) {
			coord.recordStoredBytesRefusal(err, tagged.Topics)
		}
		err = errors.Join(err, coord.finish(attemptCtx))
		spent.release(err, returned)
	}()
	steak, err = eng.Submit(attemptCtx, tagged, mode, onSteakReady)
	returned = true
	return steak, err
}

// SubmitParsedBeef is Anvil's sole boundary for a pre-parsed canonical submit.
func SubmitParsedBeef(ctx context.Context, eng *engine.Engine, beef *transaction.Beef, txid *chainhash.Hash, topics []string, atomicBeef, offChainValues []byte, mode engine.SumbitMode, onSteakReady engine.OnSteakReady) (steak overlay.Steak, err error) {
	attemptCtx, coord, err := beginSubmitAttempt(ctx, eng)
	if err != nil {
		return nil, err
	}
	attemptCtx, spent := withSpentBatch(attemptCtx)
	returned := false // stays false when the engine panics, so a panic reports nothing
	defer func() {
		if errors.Is(err, ErrDeclaredStorageFull) {
			coord.recordStoredBytesRefusal(err, topics)
		}
		err = errors.Join(err, coord.finish(attemptCtx))
		spent.release(err, returned)
	}()
	ctx = submitDecisionContext(attemptCtx, eng, topics)
	if declaredadmission.HasSubmitFilters(ctx) && beef != nil {
		if len(atomicBeef) == 0 {
			ctx = sidecar.WithAdmissionSubject(ctx, txid, nil, beef.Clone())
		} else {
			ctx = sidecar.WithAdmissionSubject(ctx, txid, atomicBeef, nil)
		}
	}
	if broadcaster, ok := currentSubmitBroadcaster(ctx, eng, mode); ok && beef != nil {
		if tx := beef.FindTransactionByHash(txid); tx != nil {
			var finish func()
			ctx, finish = broadcaster.begin(ctx, tx)
			defer finish()
		}
	}
	steak, err = eng.SubmitParsedBeef(ctx, beef, txid, topics, atomicBeef, offChainValues, mode, onSteakReady)
	returned = true
	return steak, err
}

func currentSubmitBroadcaster(ctx context.Context, eng *engine.Engine, mode engine.SumbitMode) (*submitBroadcaster, bool) {
	if eng == nil || mode == engine.SubmitModeHistorical || !declaredadmission.HasSubmitFilters(ctx) {
		return nil, false
	}
	broadcaster, ok := eng.Broadcaster.(*submitBroadcaster)
	return broadcaster, ok
}

// SyncAdvertisements is the submit boundary for advertisement transactions
// built and submitted internally by the pinned canonical engine.
func SyncAdvertisements(ctx context.Context, eng *engine.Engine) (err error) {
	attemptCtx, coord, err := beginSubmitAttempt(ctx, eng)
	if err != nil {
		return err
	}
	attemptCtx, spent := withSpentBatch(attemptCtx)
	returned := false // stays false when the engine panics, so a panic reports nothing
	defer func() {
		err = errors.Join(err, coord.finish(attemptCtx))
		spent.release(err, returned)
	}()
	err = eng.SyncAdvertisements(attemptCtx)
	returned = true
	return err
}

func submitDecisionContext(ctx context.Context, eng *engine.Engine, topics []string) context.Context {
	if eng == nil || declaredadmission.HasSubmitFilters(ctx) {
		return ctx
	}
	if store, ok := eng.Storage.(detachedStorage); ok && store.sidecars != nil {
		ctx = store.sidecars.WithAdmissionSnapshot(ctx)
		return declaredadmission.WithSubmitFilters(ctx, topics, store.sidecars)
	}
	return ctx
}
