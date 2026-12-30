package v3engine

import (
	"context"
	"errors"
	"net/http"
	"slices"

	declaredadmission "github.com/BSVanon/Anvil/internal/overlay/declared/admission"
	"github.com/BSVanon/Anvil/internal/overlay/overlayctx"
	"github.com/BSVanon/Anvil/internal/overlay/storage"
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
	beef, tx, txid, err := transaction.ParseBeef(tagged.Beef)
	if err != nil {
		return nil, err
	}
	if tx == nil {
		return nil, engine.ErrInvalidBeef
	}
	return SubmitParsedBeef(ctx, eng, beef, txid, tagged.Topics, tagged.Beef, tagged.OffChainValues, mode, onSteakReady)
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
	var spent []*spentBatch
	returned := false // stays false when the engine panics, so a panic reports nothing
	defer func() {
		if errors.Is(err, ErrDeclaredStorageFull) {
			coord.recordStoredBytesRefusal(err, topics)
		}
		finishErr := coord.finish(attemptCtx)
		steak, err = submitResult(steak, err, finishErr, topics)
		if returned && err == nil && onSteakReady != nil && steak != nil {
			onSteakReady(&steak)
		}
		for _, batch := range spent {
			batch.release(err, returned)
		}
	}()
	attemptCtx = overlayctx.WithAdmissionBEEFLength(attemptCtx, len(atomicBeef))
	topics = distinctSubmitTopics(topics)
	completion := completionFor(eng)
	if err = completion.submitTopics(attemptCtx, eng, topics, txid, false); err != nil {
		return nil, err
	}
	ctx = submitDecisionContext(attemptCtx, eng, topics)
	if declaredadmission.HasSubmitFilters(ctx) && beef != nil {
		if len(atomicBeef) == 0 {
			ctx = sidecar.WithAdmissionSubject(ctx, txid, nil, beef.Clone())
		} else {
			ctx = sidecar.WithAdmissionSubject(ctx, txid, atomicBeef, nil)
		}
	}

	ready := onSteakReady
	if ready != nil {
		onSteakReady = func(steak *overlay.Steak) {
			call := ready
			ready = nil
			if call != nil {
				call(steak)
			}
		}
	}
	var finishBroadcast, finishSubmit func()
	defer func() {
		if finishSubmit != nil {
			finishSubmit()
		}
		if finishBroadcast != nil {
			finishBroadcast()
		}
	}()
	for attempt := 0; ; attempt++ {
		runCtx, batch := withSpentBatch(ctx)
		runCtx, finishBroadcast = beginParsedBroadcast(runCtx, eng, beef, txid, mode)
		finishSubmit = completion.trackSubmit(topics, txid)
		steak, err = eng.SubmitParsedBeef(runCtx, beef, txid, topics, atomicBeef, offChainValues, mode, onSteakReady)
		finishSubmit()
		finishSubmit = nil
		if finishBroadcast != nil {
			finishBroadcast()
			finishBroadcast = nil
		}
		if errors.Is(err, storage.ErrAppliedInFlight) {
			batch.keepCommitted()
			spent = append(spent, batch)
			if attempt < len(topics) {
				// The legacy early ack snapshot belongs to the first run.
				// Once fenced, use the authoritative result of the rerun.
				ctx = overlayctx.WithTopicCommitNotifier(ctx, func(string) {})
				continue
			}
		} else {
			spent = append(spent, batch)
			if err != nil {
				_ = completion.submitTopics(attemptCtx, eng, topics, txid, true)
			}
		}
		returned = true
		return steak, err
	}
}

func beginParsedBroadcast(ctx context.Context, eng *engine.Engine, beef *transaction.Beef, txid *chainhash.Hash, mode engine.SumbitMode) (context.Context, func()) {
	if broadcaster, ok := currentSubmitBroadcaster(ctx, eng, mode); ok && beef != nil {
		if tx := beef.FindTransactionByHash(txid); tx != nil {
			return broadcaster.begin(ctx, tx)
		}
	}
	return ctx, nil
}

func distinctSubmitTopics(topics []string) []string {
	seen := make(map[string]struct{}, len(topics))
	return slices.DeleteFunc(slices.Clone(topics), func(topic string) bool {
		_, duplicate := seen[topic]
		seen[topic] = struct{}{}
		return duplicate
	})
}

func submitResult(steak overlay.Steak, err, finishErr error, topics []string) (overlay.Steak, error) {
	if finishErr == nil && errors.Is(err, storage.ErrAppliedInFlight) {
		duplicate := make(overlay.Steak, len(topics))
		for _, topic := range topics {
			duplicate[topic] = &overlay.AdmittanceInstructions{}
		}
		return duplicate, nil
	}
	return steak, errors.Join(err, finishErr)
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
