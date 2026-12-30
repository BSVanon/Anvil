package v3engine

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/BSVanon/Anvil/internal/beefnorm"
	"github.com/BSVanon/Anvil/internal/beefscan"
	"github.com/BSVanon/Anvil/internal/overlay/lookupguard"
	"github.com/BSVanon/Anvil/internal/overlay/provenance"
	"github.com/BSVanon/Anvil/internal/overlay/routeguard"
	"github.com/BSVanon/Anvil/internal/publicerr"
	"github.com/BSVanon/Anvil/internal/refusallog"
	"github.com/BSVanon/Anvil/internal/sidecar"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
)

// guard returns the routeguard.Guard the handlers draw on: Handlers.Guard, or
// the process-wide default.
func (h *Handlers) guard() *routeguard.Guard { return routeguard.Or(h.Guard) }

// readJSON takes a ticket for a JSON route and reads r's body for route, which
// takes the ticket's JSON slot once the body is in. On failure it has
// answered the request and returns false; on success the caller closes the
// ticket once it has answered.
func (h *Handlers) readJSON(w http.ResponseWriter, r *http.Request, route routeguard.Route) (*routeguard.Ticket, []byte, bool) {
	t, err := h.guard().Begin(w, r, true)
	if err != nil {
		routeguard.Refuse(w, r)
		writeGuardError(w, r, err, "")
		return nil, nil, false
	}
	body, err := t.ReadBody(w, r, route.WithMaxBody(h.MaxBodyBytes))
	if err != nil {
		t.Close()
		if route == routeguard.LookupRoute && lookupguard.WantsComplete(r) &&
			!errors.Is(err, routeguard.ErrBusy) && !errors.Is(err, routeguard.ErrReadTimeout) {
			writeError(w, http.StatusBadRequest, "failed to read body")
		} else {
			writeGuardError(w, r, err, "read body: ")
		}
		return nil, nil, false
	}
	return t, body, true
}

// submitBEEF serves the body of POST /submit once its headers have passed:
// it reads the body, normalizes and verifies the BEEF under the guard, within
// routeguard.VerifyBudget and the client's connection, and hands the
// normalized BEEF to the engine, which verifies it once more, admits and
// commits it; its lookup services get the normalized BEEF as an Atomic BEEF,
// not the bytes received. SubmitTimeout, counted from the end of the body,
// covers the guard's verification and the engine's work alike.
func (h *Handlers) submitBEEF(w http.ResponseWriter, r *http.Request, topics []string) {
	t, err := h.guard().Begin(w, r, false)
	if err != nil {
		routeguard.Refuse(w, r)
		writeGuardError(w, r, err, "")
		return
	}
	defer t.Close()
	body, err := t.ReadBody(w, r, routeguard.BEEFRoute.WithMaxBody(h.MaxBodyBytes))
	if err != nil {
		writeGuardError(w, r, err, "read body: ")
		return
	}
	if len(body) == 0 {
		writeError(w, http.StatusBadRequest, "empty body (BEEF required)")
		return
	}
	beefBytes, offChain, err := splitOffChainValues(body, r.Header.Get("x-includes-off-chain-values"))
	if err != nil {
		writePublicError(w, http.StatusBadRequest, "invalid off-chain values prefix", err)
		return
	}
	deadline := time.Now().Add(h.submitTimeout())
	vctx, vcancel := context.WithDeadline(r.Context(), deadline)
	known := h.Engine.ListTopicManagers()
	sub, err := t.PreVerify(vctx, h.Engine.ChainTracker, func(topic string) bool {
		_, ok := known[topic]
		return ok
	}, beefBytes, topics)
	vcancel()
	if err != nil {
		if r.Context().Err() == nil {
			writeGuardError(w, r, err, "submit failed: ")
		}
		return
	}
	ctx, cancel := h.submitContext(r, deadline)
	defer cancel()
	ctx = provenance.WithIngress(ctx, provenance.IngressPublic)
	ctx, notice := WithUHRPNotice(ctx)
	steak, err := SubmitParsedBeef(sub.AdmissionContext(ctx), h.Engine, sub.Beef, sub.Txid, topics, sub.Atomic, offChain, engine.SubmitModeCurrent, sub.OnSteakReady(nil))
	sub.Done()
	if err != nil {
		if errors.Is(err, ErrCompletionBusy) {
			routeguard.SetRetryAfter(w)
			writeCompleteRefusal(w, CompletionPendingRefusal())
			return
		}
		if errors.Is(err, routeguard.ErrBusy) || errors.Is(err, sidecar.ErrInvalidAdmissionBEEF) {
			writeGuardError(w, r, err, "submit failed: ")
			return
		}
		if refusal, ok := DeclaredSubmitRefusal(err); ok {
			refusallog.Log(r, refusal.HTTPStatus, refusallog.ReasonDeclaredTopicRefusal)
			logPublicError(refusal.HTTPStatus, err)
			WriteSubmitRefusal(w, refusal)
			return
		}
		writePublicError(w, submitErrorStatus(err), "submit failed", err)
		return
	}
	CountAdmittedSubmit(steak)
	WriteUHRPNotice(w, notice)
	writeJSON(w, http.StatusOK, canonicalSteak(steak))
}

// invalidTransactionCode is the error code of a BEEF that reached
// PreVerify's own verification stage and was classified invalid there --
// engine.ErrInvalidTransaction or engine.ErrInvalidBeef directly, or, now,
// any other verification verdict PreVerify returns (routeguard/verify.go's
// final switch passes a plain script, fee or merkle failure from go-sdk's
// spv.Verify straight through, unwrapped, since that failure is not one of
// PreVerify's own named sentinels). The route answers 400.
const invalidTransactionCode = "ERR_INVALID_TRANSACTION"

// writeGuardError answers a request the guard refused, or whose submit failed
// before the engine saw it: 503 with Retry-After when the node is busy, 408
// when the body was too slow, 400 with beefscan.Code for a BEEF over a cap,
// 400 for a BEEF the guard does not accept (routeguard.ErrMalformed), 400 with
// routeguard.MalformedScriptCode for an unlocking script ending in an
// undecodable instruction (routeguard.ErrMalformedScript), 422 with
// routeguard.ValidationBudgetCode for scripts over the
// verification budget, and otherwise the status the route answered before the
// guard, with prefix before the message -- the default case's status is
// unchanged by the classification below, always 400 here. The six
// guard-imposed cases (busy, slow body, too complex, refused, malformed
// script, validation budget) are rate-limit logged via refusallog so an
// operator or the canary watching this node can see refusals sent straight to
// its port without every one of a flood becoming its own log line; so is the
// default case, under ReasonInvalidTransaction and invalidTransactionCode for
// engine.ErrInvalidTransaction or engine.ErrInvalidBeef (PreVerify's own
// fallback for scripts that simply did not verify, or a BEEF with no subject)
// and any other verification verdict PreVerify returns. go-sdk's spv.Verify
// returns script, fee and merkle failures as plain
// errors, which PreVerify's final switch cannot wrap in a named sentinel
// without routeguard losing the distinction go-sdk already drew) -- except
// engine.ErrUnknownTopic, which is the guard refusing a topic name this node
// does not host, not a verdict on the transaction, and keeps
// ReasonOtherGuardError uncoded as before. Both remaining buckets are still
// the guard refusing a submit before the engine saw it, just for reasons the
// other named Reasons do not cover. The deadline-exceeded
// case is an ordinary request outcome, not the guard protecting the node, so
// it is not logged here.
func writeGuardError(w http.ResponseWriter, r *http.Request, err error, prefix string) {
	switch {
	case errors.Is(err, routeguard.ErrTooComplex):
		refusallog.Log(r, http.StatusBadRequest, refusallog.ReasonTooComplex)
		logPublicError(http.StatusBadRequest, err)
		writeJSON(w, http.StatusBadRequest, errorEnvelope{Status: "error", Code: beefscan.Code, Message: prefix + publicerr.Message(err, "BEEF too complex")})
	case errors.Is(err, routeguard.ErrMalformedScript):
		refusallog.Log(r, http.StatusBadRequest, refusallog.ReasonMalformedScript)
		logPublicError(http.StatusBadRequest, err)
		writeJSON(w, http.StatusBadRequest, errorEnvelope{Status: "error", Code: routeguard.MalformedScriptCode, Message: prefix + publicerr.Message(err, "malformed script")})
	case errors.Is(err, routeguard.ErrExpectedBEEF):
		refusallog.Log(r, http.StatusBadRequest, refusallog.ReasonRefusedBEEF)
		writePublicError(w, http.StatusBadRequest, prefix+"expected BEEF; a raw transaction cannot be verified", err)
	case errors.Is(err, routeguard.ErrUnbacked):
		refusallog.Log(r, http.StatusBadRequest, refusallog.ReasonRefusedBEEF)
		writePublicError(w, http.StatusBadRequest, prefix+"BEEF input ancestry is missing; extended format alone is not accepted", err)
	case errors.Is(err, routeguard.ErrMalformed):
		refusallog.Log(r, http.StatusBadRequest, refusallog.ReasonRefusedBEEF)
		writePublicError(w, http.StatusBadRequest, prefix+"invalid BEEF", err)
	case errors.Is(err, routeguard.ErrValidationBudget):
		refusallog.Log(r, http.StatusUnprocessableEntity, refusallog.ReasonValidationBudget)
		logPublicError(http.StatusUnprocessableEntity, err)
		writeJSON(w, http.StatusUnprocessableEntity, errorEnvelope{Status: "error", Code: routeguard.ValidationBudgetCode, Message: prefix + publicerr.Message(err, "validation timed out")})
	case errors.Is(err, beefnorm.ErrNoSubject), errors.Is(err, beefnorm.ErrAtomicTooShort), errors.Is(err, beefnorm.ErrNestedAtomic):
		refusallog.Log(r, http.StatusBadRequest, refusallog.ReasonInvalidTransaction)
		logPublicError(http.StatusBadRequest, err)
		writeJSON(w, http.StatusBadRequest, errorEnvelope{Status: "error", Code: invalidTransactionCode, Message: prefix + publicerr.Message(err, "invalid transaction")})
	case errors.Is(err, routeguard.ErrBusy):
		refusallog.Log(r, http.StatusServiceUnavailable, refusallog.ReasonBusy)
		routeguard.SetRetryAfter(w)
		writePublicError(w, http.StatusServiceUnavailable, publicerr.Message(err, "node busy"), err)
	case errors.Is(err, routeguard.ErrReadTimeout):
		refusallog.Log(r, http.StatusRequestTimeout, refusallog.ReasonSlowBody)
		writePublicError(w, http.StatusRequestTimeout, publicerr.Message(err, "request body timed out"), err)
	case errors.Is(err, context.DeadlineExceeded):
		writePublicError(w, submitErrorStatus(err), prefix+"submit timed out", err)
	case errors.Is(err, engine.ErrUnknownTopic):
		refusallog.Log(r, http.StatusBadRequest, refusallog.ReasonOtherGuardError)
		writePublicError(w, http.StatusBadRequest, prefix+"unknown topic", err)
	default:
		refusallog.Log(r, http.StatusBadRequest, refusallog.ReasonInvalidTransaction)
		logPublicError(http.StatusBadRequest, err)
		writeJSON(w, http.StatusBadRequest, errorEnvelope{Status: "error", Code: invalidTransactionCode, Message: prefix + "invalid transaction"})
	}
}
