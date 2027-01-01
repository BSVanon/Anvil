package legacyshim

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"github.com/BSVanon/Anvil/internal/counters"
	"github.com/BSVanon/Anvil/internal/overlay/gaspstatus"
	"github.com/BSVanon/Anvil/internal/overlay/lookupguard"
	"github.com/BSVanon/Anvil/internal/overlay/overlayctx"
	"github.com/BSVanon/Anvil/internal/overlay/routeguard"
	"github.com/BSVanon/Anvil/internal/overlay/topics"
	"github.com/BSVanon/Anvil/internal/overlay/v3engine"
	"github.com/BSVanon/Anvil/internal/sidecar"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
)

// Query translates a legacy lookup body into the canonical lookup question,
// then reconstructs the legacy output metadata from each bounded BEEF.
func (s *Shim) Query(w http.ResponseWriter, r *http.Request) {
	claims := s.TopicSync.BracketLookup(w)
	w = claims
	s.writeSyncHeaders(w)
	complete := lookupguard.WantsComplete(r)
	if complete && !lookupguard.ValidComplete(r) {
		writeCompleteRefusal(w, v3engine.BadComplete())
		return
	}
	t, body, ok := s.readGuarded(w, r, routeguard.LookupRoute, true)
	if !ok {
		return
	}
	defer t.Close()
	var q legacyLookupQuestion
	if err := json.Unmarshal(body, &q); err != nil {
		if !complete {
			logLegacyErrorDetail(http.StatusBadRequest, "legacy overlay query JSON is invalid", err)
		}
		writeLegacyError(w, http.StatusBadRequest, "invalid query")
		return
	}
	if q.Service == "" {
		writeLegacyError(w, http.StatusBadRequest, "service required")
		return
	}
	claims.Select(q.Service)
	var cursor int
	var err error
	if !complete {
		cursor, err = lookupguard.ParseCursor(r)
	}
	if err != nil {
		logLegacyErrorDetail(http.StatusBadRequest, "legacy overlay query cursor is invalid", err)
		writeLegacyError(w, http.StatusBadRequest, "invalid cursor")
		return
	}

	topicSync := s.TopicSync.HeaderValue(q.Service)
	question := &lookup.LookupQuestion{Service: q.Service, Query: q.Query}
	lookupRequest := r.WithContext(t.LookupContext(r.Context()))
	var selection *lookupguard.Selection
	if complete {
		lookupRequest = lookupRequest.WithContext(lookupguard.WithFixedDiagnostics(lookupRequest.Context()))
		if eng, ok := s.Engine.(*engine.Engine); ok {
			selection, err = lookupguard.SelectComplete(overlayctx.ReadOnly(lookupRequest.Context()), eng, question)
			if err != nil {
				writeCompleteRefusal(w, v3engine.CompleteLookupRefusal(err, true))
				return
			}
			if selection != nil {
				s.writeCompleteLookup(w, lookupRequest, t, eng, question.Service, topicSync, selection)
				return
			}
		}
	}
	result, err := s.lookup(lookupRequest, question, cursor)
	if err != nil {
		writeQueryError(w, r, err, complete)
		return
	}
	if r.Context().Err() != nil {
		return
	}
	var encoded []byte
	if len(result.Positions) != 0 {
		var page boundLegacyPage
		page, err = s.convertBoundLegacyPage(r.Context(), q.Service, &result)
		if err == nil {
			keep, checkErr := result.Terminal.Mask(overlayctx.ReadOnly(lookupRequest.Context()), page.points)
			if checkErr != nil {
				writeQueryError(w, r, checkErr, complete)
				return
			}
			page.Outputs = lookupguard.KeepPage(page.Outputs, keep)
			encoded, err = json.Marshal(page)
		}
	} else {
		var legacy *legacyLookupAnswer
		legacy, err = s.canonicalToLegacyAnswer(r.Context(), q.Service, result)
		if err != nil {
			if !complete {
				logLegacyErrorDetail(http.StatusInternalServerError, "legacy overlay answer conversion failed", err)
			}
			writeLegacyError(w, http.StatusInternalServerError, "lookup failed")
			return
		}
		// An empty bounded page still checks the serving latch.
		if _, err := result.Terminal.Mask(overlayctx.ReadOnly(lookupRequest.Context()), nil); err != nil {
			writeQueryError(w, r, err, complete)
			return
		}
		encoded, err = capLegacyAnswer(legacy, &result, cursor)
	}
	if err != nil {
		if !complete {
			logLegacyErrorDetail(http.StatusInternalServerError, "legacy overlay answer encoding failed", err)
		}
		writeLegacyError(w, http.StatusInternalServerError, "lookup failed")
		return
	}
	if topicSync != "" {
		w.Header().Set(gaspstatus.TopicSyncDoneHeader, topicSync)
	}
	if complete {
		selection.WriteCompleteHeaders(w, 0, false)
	}
	lookupguard.WriteHeaders(w, result)
	t.Close()
	boundAnswerWrite(w, len(encoded))
	counters.Lookups.Inc()
	writeJSONBytes(w, http.StatusOK, encoded)
}

func writeQueryError(w http.ResponseWriter, r *http.Request, err error, complete bool) {
	if errors.Is(err, routeguard.ErrBusy) {
		writeLegacyGuardError(w, r, err)
		return
	}
	if errors.Is(err, sidecar.ErrLookupUnavailable) {
		w.Header().Set("Retry-After", "3")
		writeLegacyError(w, http.StatusServiceUnavailable, "lookup service temporarily unavailable")
		return
	}
	if refusal, ok := v3engine.PublicLookupRefusal(err); ok {
		writeCompleteRefusal(w, refusal)
		return
	}
	if complete {
		writeCompleteRefusal(w, v3engine.CompleteLookupRefusal(err, false))
		return
	}
	logLegacyErrorDetail(http.StatusBadRequest, "legacy overlay lookup failed", err)
	writeLegacyError(w, http.StatusBadRequest, "lookup failed")
}

func (s *Shim) lookup(r *http.Request, question *lookup.LookupQuestion, cursor int) (lookupguard.Result, error) {
	ctx := overlayctx.ReadOnly(r.Context())
	if eng, ok := s.Engine.(*engine.Engine); ok {
		return lookupguard.Lookup(ctx, eng, question, cursor)
	}
	if question.Service == topics.IdentityLookupServiceName {
		return lookupguard.Result{}, lookupguard.ErrGuardedLookupRequired
	}
	answer, err := s.Engine.Lookup(ctx, question)
	return lookupguard.Result{Answer: answer}, err
}

func capLegacyAnswer(answer *legacyLookupAnswer, result *lookupguard.Result, cursor int) ([]byte, error) {
	encoded, err := json.Marshal(answer)
	if err != nil || int64(len(encoded)) <= routeguard.LookupAllowance {
		return encoded, err
	}
	if len(answer.Outputs) == 0 {
		return nil, fmt.Errorf("lookup response is over %d bytes", routeguard.LookupAllowance)
	}

	all := answer.Outputs
	answer.Outputs = nil
	empty, err := json.Marshal(answer)
	if err != nil {
		return nil, err
	}
	baseSize := int64(len(empty) + len(`,"outputs":[]`))
	pageSize := baseSize
	outputs := make([]legacyAdmittedOutput, 0, len(all))
	omitted := 0
	for i, output := range all {
		item, err := json.Marshal(output)
		if err != nil {
			return nil, err
		}
		size := int64(len(item))
		if baseSize+size > routeguard.LookupAllowance {
			omitted++
			continue
		}
		if len(outputs) > 0 {
			size++ // comma between outputs
		}
		if pageSize+size > routeguard.LookupAllowance {
			result.Truncated = true
			result.Next = cursor + i
			if len(answer.positions) != 0 {
				position := answer.positions[i]
				result.Next = position.Cursor
				result.Omitted = position.Omitted
			}
			break
		}
		pageSize += size
		outputs = append(outputs, output)
	}
	answer.Outputs = outputs
	result.Omitted += omitted
	return json.Marshal(answer)
}
