package v3engine

import (
	"context"
	"errors"
	"net/http"

	declaredadmission "github.com/BSVanon/Anvil/internal/overlay/declared/admission"
	"github.com/BSVanon/Anvil/internal/overlay/topics"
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
	ctx = markCurrentSubmission(ctx, mode)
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

// markCurrentSubmission tells the topic managers a submit is new to this node
// (not a historical GASP or journal delivery), which is what the legacy UHRP
// cutoff keys on.
func markCurrentSubmission(ctx context.Context, mode engine.SumbitMode) context.Context {
	if mode == engine.SubmitModeHistorical {
		return ctx
	}
	return topics.WithCurrentSubmission(ctx)
}

// MarkCurrentSubmission is markCurrentSubmission for a current-mode submit
// that reaches a raw engine (the legacy shim's non-canonical fallback).
func MarkCurrentSubmission(ctx context.Context) context.Context {
	return markCurrentSubmission(ctx, engine.SubmitModeCurrent)
}

// WithUHRPNotice returns ctx carrying a collector for a legacy UHRP advert the
// submit refused or admitted; a submit route passes it to the submit and then
// WriteUHRPNotice.
func WithUHRPNotice(ctx context.Context) (context.Context, *topics.UHRPNotice) {
	return topics.WithUHRPNotice(ctx)
}

// WriteUHRPNotice sets the fixed X-Overlay-Notice value on a submit answer
// when a legacy UHRP advert was refused (uhrp_legacy_refused) or admitted
// from a current submission (uhrp_legacy_deprecated, which also counts for the
// overlay.uhrp_legacy doctor row). It must run before the status line.
func WriteUHRPNotice(w http.ResponseWriter, n *topics.UHRPNotice) {
	value := n.Value()
	if value == "" {
		return
	}
	if n.Admitted() && !n.Refused() {
		topics.CountUHRPLegacySubmit()
	}
	h := w.Header()
	h.Set(topics.UHRPNoticeHeader, value)
	// A browser app can read the header only if the CORS wrapper's expose
	// list names it; extend that list on this answer alone so every other
	// response keeps its bytes.
	if exposed := h.Get("Access-Control-Expose-Headers"); exposed != "" {
		h.Set("Access-Control-Expose-Headers", exposed+", "+topics.UHRPNoticeHeader)
	}
}

// SubmitParsedBeef is Anvil's sole boundary for a pre-parsed canonical submit.
func SubmitParsedBeef(ctx context.Context, eng *engine.Engine, beef *transaction.Beef, txid *chainhash.Hash, topics []string, atomicBeef, offChainValues []byte, mode engine.SumbitMode, onSteakReady engine.OnSteakReady) (steak overlay.Steak, err error) {
	ctx = markCurrentSubmission(ctx, mode)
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
