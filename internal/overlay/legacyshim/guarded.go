package legacyshim

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"runtime/debug"
	"time"

	"github.com/BSVanon/Anvil/internal/beefnorm"
	"github.com/BSVanon/Anvil/internal/beefscan"
	"github.com/BSVanon/Anvil/internal/logaddr"
	"github.com/BSVanon/Anvil/internal/overlay/overlayctx"
	"github.com/BSVanon/Anvil/internal/overlay/provenance"
	"github.com/BSVanon/Anvil/internal/overlay/routeguard"
	"github.com/BSVanon/Anvil/internal/overlay/v3engine"
	"github.com/BSVanon/Anvil/internal/publicerr"
	"github.com/BSVanon/Anvil/internal/refusallog"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/overlay"
)

// guard returns the routeguard.Guard the legacy routes draw on: Shim.Guard,
// or the process-wide default the canonical routes share.
func (s *Shim) guard() *routeguard.Guard { return routeguard.Or(s.Guard) }

// readGuarded takes a ticket for route and reads r's body; when jsonRoute,
// the read takes the ticket's JSON slot once the body is in. On failure it
// has answered the request and returns false; on success the caller owns the
// ticket.
func (s *Shim) readGuarded(w http.ResponseWriter, r *http.Request, route routeguard.Route, jsonRoute bool) (*routeguard.Ticket, []byte, bool) {
	t, err := s.guard().Begin(w, r, jsonRoute)
	if err != nil {
		routeguard.Refuse(w, r)
		writeLegacyGuardError(w, r, err)
		return nil, nil, false
	}
	body, err := t.ReadBody(w, r, route.WithMaxBody(s.MaxBodyBytes))
	if err != nil {
		t.Close()
		if errors.Is(err, routeguard.ErrBusy) || errors.Is(err, routeguard.ErrReadTimeout) {
			writeLegacyGuardError(w, r, err)
		} else {
			// Neither busy nor slow: an *http.MaxBytesError (body over its
			// cap) or another read error ReadBody passed through as-is —
			// still the guard refusing the body, just not through
			// writeLegacyGuardError's envelope, so it is logged here
			// directly under its own reason.
			refusallog.Log(r, http.StatusBadRequest, refusallog.ReasonBodyRejected)
			writeLegacyError(w, http.StatusBadRequest, "failed to read body")
		}
		return nil, nil, false
	}
	return t, body, true
}

// guardedSubmit is one /overlay/submit the guard has admitted. sub is nil
// when the engine is not an *engine.Engine (the tests' fakes), which then gets
// the BEEF through Submit unverified by the guard.
type guardedSubmit struct {
	t   *routeguard.Ticket
	sub *routeguard.Submit
}

// preVerify normalizes and verifies the BEEF under the guard, as the
// canonical /submit does, before the engine sees it, within
// routeguard.VerifyBudget, the client's connection and deadline. On error
// the ticket is still the caller's.
func (s *Shim) preVerify(r *http.Request, deadline time.Time, t *routeguard.Ticket, beefBytes []byte, topics []string) (*guardedSubmit, error) {
	eng, ok := s.Engine.(*engine.Engine)
	if !ok {
		return &guardedSubmit{t: t}, nil
	}
	ctx, cancel := context.WithDeadline(r.Context(), deadline)
	defer cancel()
	known := eng.ListTopicManagers()
	sub, err := t.PreVerify(ctx, eng.ChainTracker, func(topic string) bool {
		_, ok := known[topic]
		return ok
	}, beefBytes, topics)
	if err != nil {
		return nil, err
	}
	return &guardedSubmit{t: t, sub: sub}, nil
}

// errSubmitPanicked is the outcome of an engine submit that panicked.
var errSubmitPanicked = publicerr.New("internal error while submitting")

// runSubmit runs the engine's submit on the detached goroutine and returns
// its outcome. A guarded submit hands the engine the normalized BEEF, and its
// lookup services get it as an Atomic BEEF (routeguard.Submit.Atomic) rather
// than beefBytes. A panic anywhere below it, go-sdk's broadcast and lookup
// code included, is logged with its stack and becomes a 500 for this submit,
// not the end of the process. Once the engine returns, everything the submit
// held from the guard is returned.
func (s *Shim) runSubmit(ctx context.Context, g *guardedSubmit, beefBytes []byte, topics []string, onSteakReady engine.OnSteakReady) (out submitOutcome) {
	ctx = provenance.WithIngress(ctx, provenance.IngressPublic)
	defer func() {
		if recover() != nil {
			slog.Error("legacyshim: overlay engine panicked during /overlay/submit", "stack", logaddr.PanicStack(string(debug.Stack())))
			out = submitOutcome{err: errSubmitPanicked}
		}
		if g.sub != nil {
			g.sub.Done()
		} else {
			g.t.Close()
		}
	}()
	var steak overlay.Steak
	var err error
	if g.sub != nil {
		eng := s.Engine.(*engine.Engine)
		steak, err = v3engine.SubmitParsedBeef(g.sub.AdmissionContext(ctx), eng, g.sub.Beef, g.sub.Txid, topics, g.sub.Atomic, nil, engine.SubmitModeCurrent, g.sub.OnSteakReady(onSteakReady))
	} else {
		steak, err = s.Engine.Submit(v3engine.MarkCurrentSubmission(overlayctx.WithAdmissionBEEFLength(ctx, len(beefBytes))), overlay.TaggedBEEF{Beef: beefBytes, Topics: topics}, engine.SubmitModeCurrent, onSteakReady)
	}
	return submitOutcome{steak: steak, err: err}
}

// refuseIncomplete checks the transaction pair on both acknowledgement paths.
// When a request returns without commit notifications, the applied check
// also covers topics the engine did not reach before hitting a fence.
func (s *Shim) refuseIncomplete(w http.ResponseWriter, ctx context.Context, g *guardedSubmit, topics []string, checkApplied bool) bool {
	if g.sub == nil {
		return false
	}
	engineStore := s.Engine.(*engine.Engine).Storage
	store, ok := engineStore.(interface {
		HasOwed(string, *chainhash.Hash) (bool, error)
	})
	if !ok {
		return false
	}
	for _, topic := range topics {
		if checkApplied {
			applied, err := engineStore.DoesAppliedTransactionExist(ctx, &overlay.AppliedTransaction{Topic: topic, Txid: g.sub.Txid})
			if !applied || err != nil {
				writeCompletionPending(w)
				return true
			}
		}
		owed, err := store.HasOwed(topic, g.sub.Txid)
		if owed || err != nil {
			writeCompletionPending(w)
			return true
		}
	}
	return false
}

func writeCompletionPending(w http.ResponseWriter) {
	routeguard.SetRetryAfter(w)
	writeCompleteRefusal(w, v3engine.CompletionPendingRefusal())
}

// invalidTransactionCode is the error code of a BEEF that reached
// PreVerify's own verification stage and was classified invalid there. See
// the matching constant and its doc in v3engine/guarded.go, which this
// mirrors.
const invalidTransactionCode = "ERR_INVALID_TRANSACTION"

// writeLegacyGuardError answers, in the legacy {"error": msg} envelope, a
// request the guard refused or whose BEEF failed before the engine saw it:
// 503 with Retry-After when the node is busy, 408 when the body was too slow,
// 400 with beefscan.Code for a BEEF over a cap, 400 with
// routeguard.MalformedScriptCode for an unlocking script ending in an
// undecodable instruction (routeguard.ErrMalformedScript), 400 for a BEEF
// the guard does not accept (routeguard.ErrMalformed),
// 422 with routeguard.ValidationBudgetCode for scripts over the verification
// budget, and otherwise the status the engine's own error got before the
// guard (statusForSubmitError). The six named guard-imposed cases are
// rate-limit logged via refusallog, as the canonical route's writeGuardError
// does; a context.DeadlineExceeded (preVerify's own deadline, not r's) is
// carved out unlogged, matching writeGuardError, since outlasting a
// verification deadline is an ordinary outcome, not the guard refusing a
// flood.
//
// The true default -- any other error reaching here -- first asks
// statusForSubmitError for a status, as before, which still answers 422 for
// engine.ErrInvalidTransaction or engine.ErrInvalidBeef directly and 400 for
// engine.ErrUnknownTopic; invalidTransactionReason logs ReasonInvalidTransaction
// for the first two and ReasonOtherGuardError for the rest, unchanged. But
// when statusForSubmitError's own answer is its generic 500 -- which, at
// this call site, only ever means a verification verdict PreVerify returned
// that is not one of its named sentinels, since this function (unlike
// statusForSubmitError's other call site, the engine's own post-admission
// Submit error in routes.go) never sees anything but a Begin, ReadBody or
// PreVerify-stage error -- that 500 is overridden to 400 with
// invalidTransactionCode and ReasonInvalidTransaction instead: go-sdk's
// spv.Verify returns script, fee and merkle failures as plain errors, which
// routeguard/verify.go's final switch
// passes straight through, and the client's BEEF failing to verify is not a
// node fault.
func writeLegacyGuardError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, routeguard.ErrBusy):
		refusallog.Log(r, http.StatusServiceUnavailable, refusallog.ReasonBusy)
		routeguard.SetRetryAfter(w)
		writeLegacyPublicError(w, http.StatusServiceUnavailable, publicerr.Message(err, "node busy"), err)
	case errors.Is(err, routeguard.ErrReadTimeout):
		refusallog.Log(r, http.StatusRequestTimeout, refusallog.ReasonSlowBody)
		writeLegacyPublicError(w, http.StatusRequestTimeout, publicerr.Message(err, "request body timed out"), err)
	case errors.Is(err, routeguard.ErrTooComplex):
		refusallog.Log(r, http.StatusBadRequest, refusallog.ReasonTooComplex)
		logLegacyPublicError(http.StatusBadRequest, err)
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": publicerr.Message(err, "BEEF too complex"), "code": beefscan.Code})
	case errors.Is(err, routeguard.ErrMalformedScript):
		refusallog.Log(r, http.StatusBadRequest, refusallog.ReasonMalformedScript)
		logLegacyPublicError(http.StatusBadRequest, err)
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": publicerr.Message(err, "malformed script"), "code": routeguard.MalformedScriptCode})
	case errors.Is(err, routeguard.ErrExpectedBEEF):
		refusallog.Log(r, http.StatusBadRequest, refusallog.ReasonRefusedBEEF)
		writeLegacyPublicError(w, http.StatusBadRequest, "expected BEEF; a raw transaction cannot be verified", err)
	case errors.Is(err, routeguard.ErrUnbacked):
		refusallog.Log(r, http.StatusBadRequest, refusallog.ReasonRefusedBEEF)
		writeLegacyPublicError(w, http.StatusBadRequest, "BEEF input ancestry is missing; extended format alone is not accepted", err)
	case errors.Is(err, routeguard.ErrMalformed):
		refusallog.Log(r, http.StatusBadRequest, refusallog.ReasonRefusedBEEF)
		writeLegacyPublicError(w, http.StatusBadRequest, "invalid BEEF", err)
	case errors.Is(err, routeguard.ErrValidationBudget):
		refusallog.Log(r, http.StatusUnprocessableEntity, refusallog.ReasonValidationBudget)
		logLegacyPublicError(http.StatusUnprocessableEntity, err)
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": publicerr.Message(err, "validation timed out"), "code": routeguard.ValidationBudgetCode})
	case errors.Is(err, beefnorm.ErrNoSubject), errors.Is(err, beefnorm.ErrAtomicTooShort), errors.Is(err, beefnorm.ErrNestedAtomic):
		refusallog.Log(r, http.StatusBadRequest, refusallog.ReasonInvalidTransaction)
		logLegacyPublicError(http.StatusBadRequest, err)
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": publicerr.Message(err, "invalid transaction"), "code": invalidTransactionCode})
	case errors.Is(err, context.DeadlineExceeded):
		writeLegacyPublicError(w, statusForSubmitError(err), "submit timed out", err)
	default:
		status := statusForSubmitError(err)
		if status == http.StatusInternalServerError {
			refusallog.Log(r, http.StatusBadRequest, refusallog.ReasonInvalidTransaction)
			logLegacyPublicError(http.StatusBadRequest, err)
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid transaction", "code": invalidTransactionCode})
			return
		}
		refusallog.Log(r, status, invalidTransactionReason(err))
		message := "invalid transaction"
		if errors.Is(err, engine.ErrUnknownTopic) {
			message = "unknown topic"
		}
		writeLegacyPublicError(w, status, message, err)
	}
}

// invalidTransactionReason is ReasonInvalidTransaction for
// engine.ErrInvalidTransaction or engine.ErrInvalidBeef, and
// ReasonOtherGuardError for every other error writeLegacyGuardError's
// default branch logs when statusForSubmitError already named it (unknown
// topic, or a deadline). It changes no
// status code there: statusForSubmitError still decides that, unchanged. The
// branch where statusForSubmitError does not name the error (its generic
// 500) does not call this: see writeLegacyGuardError's default case.
func invalidTransactionReason(err error) refusallog.Reason {
	if errors.Is(err, engine.ErrInvalidTransaction) || errors.Is(err, engine.ErrInvalidBeef) {
		return refusallog.ReasonInvalidTransaction
	}
	return refusallog.ReasonOtherGuardError
}
