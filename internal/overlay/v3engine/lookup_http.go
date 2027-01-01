package v3engine

import (
	"encoding/json"
	"errors"
	"net/http"

	"github.com/BSVanon/Anvil/internal/counters"
	"github.com/BSVanon/Anvil/internal/overlay/gaspstatus"
	"github.com/BSVanon/Anvil/internal/overlay/lookupguard"
	"github.com/BSVanon/Anvil/internal/overlay/routeguard"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
)

// Lookup handles POST /lookup. Body is the canonical LookupQuestion
// JSON shape `{service, query}`. Both fields are required per pinned
// vector overlay.lookup.5; missing query → 400.
//
// When `x-aggregation: yes` the response is a binary
// application/octet-stream aggregated payload per vector
// overlay.lookup.3:
//
//	varint(numOutpoints) +
//	foreach[ txid(32 bytes in display order) + varint(outputIndex) +
//	         varint(contextLen) + context ] +
//	BEEF bytes (a single BEEF carrying every output's tx)
//
// `context` is a TS-only extension (the Go lookup.OutputListItem has
// no Context field), so the Go canonical impl writes varint(0) for
// each entry. Documented divergence; tracked as a parity item.
//
// Unknown service maps to 400 per overlay.lookup.6 status_oneof.
// Error envelope is the canonical `{status:"error",message:string}`
// shape (vector overlay.lookup.10).
func (h *Handlers) Lookup(w http.ResponseWriter, r *http.Request) {
	// Stamp the GASP readiness headers before the status line, so the answer
	// and the node's sync-state are bound atomically (matches the legacy
	// /overlay/query behavior). They ride on every response — 200 and 4xx —
	// so a caller can bind freshness to the exact answer regardless of outcome.
	claims := h.TopicSync.BracketLookup(w)
	w = claims
	h.writeSyncHeaders(w)
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "POST required")
		return
	}
	complete := lookupguard.WantsComplete(r)
	if complete && !lookupguard.ValidComplete(r) {
		writeCompleteRefusal(w, BadComplete())
		return
	}
	t, body, ok := h.readJSON(w, r, routeguard.LookupRoute)
	if !ok {
		return
	}
	defer t.Close()
	var raw struct {
		Service string          `json:"service"`
		Query   json.RawMessage `json:"query"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		if complete {
			writeError(w, http.StatusBadRequest, "invalid lookup question")
		} else {
			writePublicError(w, http.StatusBadRequest, "invalid lookup question", err)
		}
		return
	}
	if raw.Service == "" {
		writeError(w, http.StatusBadRequest, "service required")
		return
	}
	if len(raw.Query) == 0 || string(raw.Query) == "null" {
		writeError(w, http.StatusBadRequest, "query required")
		return
	}
	claims.Select(raw.Service)
	if complete {
		h.lookupComplete(w, r, t, &lookup.LookupQuestion{Service: raw.Service, Query: raw.Query})
		return
	}
	cursor, err := lookupguard.ParseCursor(r)
	if err != nil {
		writePublicError(w, http.StatusBadRequest, "invalid cursor", err)
		return
	}
	topicSync := h.TopicSync.HeaderValue(raw.Service)
	request := r.WithContext(t.LookupContext(r.Context()))
	result, err := boundedLookupForWire(request, h.Engine, &lookup.LookupQuestion{
		Service: raw.Service,
		Query:   raw.Query,
	}, cursor, r.Header.Get("x-aggregation") == "yes")
	if err != nil {
		if errors.Is(err, engine.ErrUnknownTopic) {
			writeError(w, http.StatusBadRequest, "unknown lookup service: "+raw.Service)
			return
		}
		writeLookupError(w, err)
		return
	}
	if r.Header.Get("x-aggregation") == "yes" {
		result, err = capAggregatedAnswer(result, cursor)
		if err != nil {
			writePublicError(w, http.StatusInternalServerError, "aggregate failed", err)
			return
		}
	}
	if err := result.CheckPage(readOnly(request)); err != nil {
		writeLookupError(w, err)
		return
	}
	if topicSync != "" {
		w.Header().Set(gaspstatus.TopicSyncDoneHeader, topicSync)
	}
	lookupguard.WriteHeaders(w, result)
	answer := result.Answer
	if r.Header.Get("x-aggregation") == "yes" {
		t.Close()
		if err := writeAggregatedAnswer(w, answer); err != nil {
			writePublicError(w, http.StatusInternalServerError, "aggregate failed", err)
			return
		}
		counters.Lookups.Inc()
		return
	}
	encoded, err := lookupguard.MarshalAnswer(answer)
	if err != nil {
		writePublicError(w, http.StatusInternalServerError, "encode answer failed", err)
		return
	}
	// The answer is fully serialized now: only the network write is left,
	// which this also bounds (boundAnswerWrite) as a backstop. Release t's
	// JSON slot before that write rather than at the deferred Close above,
	// so a client that opens the connection and never reads its answer no
	// longer holds that slot for as long as it keeps the connection open —
	// only for as long as everything up to this point took. Close is
	// idempotent, so the deferred call above still safely covers every
	// return before this one.
	t.Close()
	boundAnswerWrite(w, len(encoded))
	counters.Lookups.Inc()
	writeJSONBytes(w, http.StatusOK, encoded)
}
