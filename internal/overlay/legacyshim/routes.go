package legacyshim

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/bsv-blockchain/go-sdk/overlay"

	"github.com/BSVanon/Anvil/internal/overlay/lookupguard"
	"github.com/BSVanon/Anvil/internal/overlay/overlayctx"
	"github.com/BSVanon/Anvil/internal/overlay/routeguard"
	"github.com/BSVanon/Anvil/internal/overlay/v3engine"
	"github.com/BSVanon/Anvil/internal/publicerr"
	"github.com/BSVanon/Anvil/internal/refusallog"
	"github.com/BSVanon/Anvil/internal/sidecar"
)

// --- legacy wire types (kept structurally identical to the existing
// shapes in internal/overlay/engine.go so the shim is byte-for-byte
// drop-in for legacy callers) -------------------------------------------

// legacyTaggedBEEF is the JSON body shape POST /overlay/submit accepts
// (matches the existing overlay.TaggedBEEF type at
// internal/overlay/engine.go:78).
type legacyTaggedBEEF struct {
	BEEF   []byte   `json:"beef"`
	Topics []string `json:"topics"`
}

// legacyAdmittanceInstructions mirrors internal/overlay/engine.go:58
// for the legacy submit response. The canonical Steak shape carries
// uint32 indices and an AncillaryTxids field that Anvil legacy apps
// never expected; we drop AncillaryTxids and widen-cast to int.
type legacyAdmittanceInstructions struct {
	OutputsToAdmit []int `json:"outputsToAdmit"`
	CoinsToRetain  []int `json:"coinsToRetain"`
	CoinsRemoved   []int `json:"coinsRemoved,omitempty"`
}

type legacySteak map[string]*legacyAdmittanceInstructions

// legacyLookupQuestion has the same shape as both canonical
// lookup.LookupQuestion and Anvil's existing LookupQuestion at
// internal/overlay/engine.go:96 — identical JSON, kept locally so the
// shim has no compile-time dependency on Anvil's legacy overlay package.
type legacyLookupQuestion struct {
	Service string          `json:"service"`
	Query   json.RawMessage `json:"query"`
}

// legacyAdmittedOutput is the per-result shape the legacy LookupAnswer
// returned (internal/overlay/engine.go:84). The shim populates these
// fields by parsing each canonical OutputListItem's BEEF + invoking the
// per-service ScriptParser to recover Metadata.
type legacyAdmittedOutput struct {
	Txid         string          `json:"txid"`
	Vout         int             `json:"vout"`
	Topic        string          `json:"topic"`
	OutputScript []byte          `json:"outputScript,omitempty"`
	Satoshis     uint64          `json:"satoshis,omitempty"`
	Metadata     json.RawMessage `json:"metadata,omitempty"`
	Spent        bool            `json:"spent,omitempty"`
}

// legacyLookupAnswer mirrors internal/overlay/engine.go:102.
type legacyLookupAnswer struct {
	positions []lookupguard.OutputPosition
	Type      string                 `json:"type"`
	Outputs   []legacyAdmittedOutput `json:"outputs,omitempty"`
	Result    interface{}            `json:"result,omitempty"`
}

// legacyListEntry is the per-entry shape /overlay/topics and
// /overlay/services returned (internal/overlay/handlers.go:120-128 +
// :135-143). Documentation is a string + Metadata is a free-form map
// that Anvil's legacy handlers always populated from
// TopicManager.GetMetadata(). Canonical engine.MetaData is a typed
// struct — we serialise its fields under "metadata" so the legacy
// callers see something structurally similar.
//
// Topics is populated only on /overlay/services responses (matches
// legacy behaviour where lookup-service entries carried their
// indexed-topic list). Empty/nil for /overlay/topics entries.
type legacyListEntry struct {
	Documentation string         `json:"documentation"`
	Metadata      map[string]any `json:"metadata,omitempty"`
	Topics        []string       `json:"topics,omitempty"`
}

// --- registration ---------------------------------------------------------

// Middleware is the canonical http.HandlerFunc wrapper signature used
// by Anvil's api.Server.CorsWrap and the inline cors() helper at
// internal/api/server.go:270. Accepting an optional middleware on
// Register lets the boot code pass api.Server.CorsWrap so browser
// callers get the same CORS behaviour they had
// against the pre-shim handlers (cmd/anvil/main.go:717).
type Middleware func(http.HandlerFunc) http.HandlerFunc

// Register mounts every legacy /overlay/* protocol route on the given
// mux, wrapping each handler with the supplied middleware. Pass nil
// for no wrapping (tests use that path). Production boot MUST pass
// api.Server.CorsWrap so browser POSTs and preflight OPTIONS get the
// correct Access-Control-* headers.
//
// Mesh routes (/overlay/lookup, /overlay/register, /overlay/deregister)
// are NOT touched — they stay registered by internal/api/server.go.
//
// Idempotent: registering twice on the same mux is a programmer error
// and net/http will panic on the second call. The mux owner is
// expected to invoke Register exactly once at boot.
func (s *Shim) Register(mux *http.ServeMux, wrap Middleware) {
	wrap = orIdentity(wrap)
	mux.HandleFunc("POST /overlay/submit", wrap(s.Submit))
	mux.HandleFunc("POST /overlay/query", wrap(s.Query))
	mux.HandleFunc("GET /overlay/topics", wrap(s.ListTopics))
	mux.HandleFunc("GET /overlay/services", wrap(s.ListServices))
	mux.HandleFunc("OPTIONS /overlay/submit", wrap(s.optionsOK))
	mux.HandleFunc("OPTIONS /overlay/query", wrap(s.optionsOK))
}

// orIdentity returns wrap when non-nil, or a pass-through wrapper that
// invokes the handler as-is. Keeps the call sites in Register concise.
func orIdentity(wrap Middleware) Middleware {
	if wrap != nil {
		return wrap
	}
	return func(h http.HandlerFunc) http.HandlerFunc { return h }
}

// optionsOK is the canned CORS preflight responder kept identical to
// the existing one in internal/overlay/handlers.go:22-23. The actual
// Access-Control-* headers are written by the CorsWrap middleware
// wrapping this handler; we just need a 200 body.
func (s *Shim) optionsOK(w http.ResponseWriter, r *http.Request) {}

// --- POST /overlay/submit ------------------------------------------------

// Submit accepts the legacy submit body in either of two shapes the
// existing internal/overlay/handlers.go:33-87 supported:
//
//  1. JSON: { "beef": <bytes>, "topics": ["tm_uhrp", ...] }
//  2. Binary: application/octet-stream body + X-Topics header
//
// Translates into overlay.TaggedBEEF and calls the canonical
// engine.Submit with SubmitModeCurrent. Returns the canonical Steak
// reshaped into the legacy AdmittanceInstructions JSON so apps don't
// notice the swap.
//
// Error envelope matches the existing legacy `{"error": msg}` shape —
// NOT the canonical `{status, message}` envelope — because legacy
// callers parse the error field directly, so the compatibility route keeps
// that envelope.
func (s *Shim) Submit(w http.ResponseWriter, r *http.Request) {
	t, body, ok := s.readGuarded(w, r, routeguard.BEEFRoute, false)
	if !ok {
		return
	}
	launched := false // once true, the engine goroutine owns the ticket
	defer func() {
		if !launched {
			t.Close()
		}
	}()

	var beefBytes []byte
	var topicList []string

	if r.Header.Get("Content-Type") == "application/octet-stream" {
		beefBytes = body
		hdr := r.Header.Get("X-Topics")
		if hdr != "" {
			if err := json.Unmarshal([]byte(hdr), &topicList); err != nil {
				writeLegacyError(w, http.StatusBadRequest, "invalid X-Topics header")
				return
			}
		}
	} else {
		var tagged legacyTaggedBEEF
		if err := json.Unmarshal(body, &tagged); err != nil {
			logLegacyErrorDetail(http.StatusBadRequest, "legacy overlay submit JSON is invalid", err)
			writeLegacyError(w, http.StatusBadRequest, "invalid JSON")
			return
		}
		beefBytes = tagged.BEEF
		topicList = tagged.Topics
	}

	if len(beefBytes) == 0 {
		writeLegacyError(w, http.StatusBadRequest, "empty transaction data")
		return
	}
	if len(topicList) == 0 {
		writeLegacyError(w, http.StatusBadRequest, "no topics specified")
		return
	}
	distinctTopics, err := dedupTopics(topicList)
	if err != nil {
		logLegacyErrorDetail(http.StatusBadRequest, "legacy overlay submit topics are invalid", err)
		writeLegacyError(w, http.StatusBadRequest, tooManyTopicsMessage)
		return
	}
	topicList = distinctTopics
	deadline := time.Now().Add(submitBackgroundCap)
	g, err := s.preVerify(r, deadline, t, beefBytes, topicList)
	if err != nil {
		if r.Context().Err() == nil {
			writeLegacyGuardError(w, r, err)
		}
		return
	}

	// The engine's Submit performs local admission + per-topic durable commit and
	// THEN runs best-effort cross-node SHIP/SLAP propagation synchronously. That
	// propagation cannot be bounded by our context: the go-sdk topic facilitator
	// ignores the caller context (overlay/topic/facilitator.go:35), and each of
	// its POSTs to another host is bounded only by netguard.SubmitTimeout, 15 s
	// for the whole exchange. So a slow or dead federation peer used to hang
	// /overlay/submit until its timeout elapsed and the upstream surfaced a
	// 500 — even though the order was already committed locally and
	// discoverable on this node.
	//
	// We run Submit on a goroutine whose context is (a) detached from the client
	// connection — a disconnect can't abort a half-finished commit — and (b)
	// capped at submitBackgroundCap, which ends verification, admission and the
	// start of propagation; propagation already under way can keep the
	// goroutine up to 15 s past the cap. The engine commits
	// topics ONE AT A TIME (commitAdmittedOutputs loops Topics); the storage layer
	// fires a per-topic notifier (overlayctx) as each topic becomes durable —
	// freshly via InsertAppliedTransaction, or already-durable (a re-submit) via
	// DoesAppliedTransactionExist. We ack success only once EVERY submitted topic
	// has committed, so a 200 always means the WHOLE submit is durable — never a
	// partial commit where a later topic failed after an earlier one succeeded.
	// Best-effort cross-node propagation then finishes in the background. If any
	// topic's commit fails (or the tx is rejected before commit), that topic never
	// signals, coverage never completes, and the engine's error arrives via `done`
	// and is surfaced.
	bgCtx, cancel := context.WithDeadline(context.WithoutCancel(r.Context()), deadline)
	bgCtx, uhrpNotice := v3engine.WithUHRPNotice(bgCtx)

	// Distinct topics we must see durably committed before acking. A buffered
	// channel sized to the submit means the engine goroutine never blocks
	// signalling, and a non-blocking send keeps it safe even on degenerate
	// duplicate-topic input (which then simply falls through to `done`).
	expected := distinctTopicSet(topicList)
	committedTopics := make(chan string, len(topicList)+1)
	bgCtx = overlayctx.WithTopicCommitNotifier(bgCtx, func(topic string) {
		select {
		case committedTopics <- topic:
		default:
		}
	})

	steakReady := make(chan overlay.Steak, 1)
	done := make(chan submitOutcome, 1)
	launched = true
	go func() {
		defer cancel()
		done <- s.runSubmit(bgCtx, g, beefBytes, topicList, func(st *overlay.Steak) {
			// Fires after admission identifies outputs for all topics, before the
			// commit loop. The steak map is fully built and stable here; snapshot
			// it (race-free, pre-commit) so we have admittance instructions to
			// return once every topic is committed. (The commit loop later appends
			// CoinsRemoved to entries that spend prior overlay coins; that field is
			// omitempty and unread by current callers, and the authoritative
			// `done` steak carries it whenever propagation isn't slow.)
			if st != nil {
				select {
				case steakReady <- cloneSteak(*st):
				default:
				}
			}
		})
	}()

	respond := func(out submitOutcome) {
		if out.err != nil {
			if errors.Is(out.err, routeguard.ErrBusy) || errors.Is(out.err, sidecar.ErrInvalidAdmissionBEEF) {
				writeLegacyGuardError(w, r, out.err)
				return
			}
			if refusal, ok := v3engine.DeclaredSubmitRefusal(out.err); ok {
				refusallog.Log(r, refusal.HTTPStatus, refusallog.ReasonDeclaredTopicRefusal)
				logLegacyErrorDetail(refusal.HTTPStatus, "legacy overlay submit failed", out.err)
				v3engine.WriteSubmitRefusal(w, refusal)
				return
			}
			status := statusForSubmitError(out.err)
			fallback := "submit failed"
			switch status {
			case http.StatusBadRequest:
				fallback = "unknown topic"
			case http.StatusUnprocessableEntity:
				fallback = "invalid transaction"
			case http.StatusGatewayTimeout:
				fallback = "submit timed out"
			}
			logLegacyErrorDetail(status, "legacy overlay submit failed", out.err)
			writeLegacyError(w, status, publicerr.Message(out.err, fallback))
			return
		}
		v3engine.CountAdmittedSubmit(out.steak)
		v3engine.WriteUHRPNotice(w, uhrpNotice)
		writeJSON(w, http.StatusOK, canonicalToLegacySteak(out.steak))
	}

	seen := make(map[string]struct{}, len(expected))
	for {
		select {
		case out := <-done:
			// Engine fully returned: fast-path success (propagation was quick or a
			// no-op), or an error — rejected before admission, or a commit failure
			// where some topic never signalled. Authoritative either way.
			respond(out)
			return
		case topic := <-committedTopics:
			if _, ok := expected[topic]; !ok {
				continue
			}
			seen[topic] = struct{}{}
			if len(seen) < len(expected) {
				continue
			}
			// Every submitted topic is durably committed. Return without waiting on
			// best-effort propagation. Prefer the authoritative engine result if
			// it's already in (carries full CoinsRemoved); otherwise the pre-commit
			// admittance snapshot, while propagation finishes in the background.
			select {
			case out := <-done:
				respond(out)
			case steak := <-steakReady:
				v3engine.CountAdmittedSubmit(steak)
				v3engine.WriteUHRPNotice(w, uhrpNotice)
				writeJSON(w, http.StatusOK, canonicalToLegacySteak(steak))
			}
			return
		case <-r.Context().Done():
			// Client gave up; the background submit continues to durable completion.
			return
		}
	}
}

// submitBackgroundCap bounds the detached submit goroutine's engine work:
// verification, admission, commit and the start of propagation. The route
// answers by then (504 at the cap). Propagation's POSTs ignore the context,
// so the goroutine can run up to netguard.SubmitTimeout (15 s) past the cap,
// 45 s after the request at most (measured 44.5 s, TestSubmitChain_WorstCase
// in this package), under nginx's default 60 s proxy_read_timeout
// (deploy/nginx-anvil.conf) — the prior 45 + 15 = 60 s cap left no margin
// below that default. Kept equal to
// v3engine.DefaultSubmitTimeout so both submit routes give up at the same
// point.
const submitBackgroundCap = 30 * time.Second

// submitOutcome is the result of a background engine.Submit.
type submitOutcome struct {
	steak overlay.Steak
	err   error
}

// distinctTopicSet collapses the submitted topic list to the set of distinct
// names the engine will commit — the coverage target the handler waits for
// before acking success.
func distinctTopicSet(topics []string) map[string]struct{} {
	set := make(map[string]struct{}, len(topics))
	for _, t := range topics {
		set[t] = struct{}{}
	}
	return set
}

// cloneSteak deep-copies a steak so the value handed to the HTTP response is a
// stable snapshot. It is invoked inside onSteakReady (before the engine's
// commit step mutates the instructions, e.g. appending CoinsRemoved), so the
// copy is race-free.
func cloneSteak(s overlay.Steak) overlay.Steak {
	if s == nil {
		return nil
	}
	out := make(overlay.Steak, len(s))
	for topic, inst := range s {
		if inst == nil {
			out[topic] = nil
			continue
		}
		cp := *inst
		cp.OutputsToAdmit = append([]uint32(nil), inst.OutputsToAdmit...)
		cp.CoinsToRetain = append([]uint32(nil), inst.CoinsToRetain...)
		cp.CoinsRemoved = append([]uint32(nil), inst.CoinsRemoved...)
		out[topic] = &cp
	}
	return out
}
