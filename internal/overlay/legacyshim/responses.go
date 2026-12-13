package legacyshim

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"

	"github.com/BSVanon/Anvil/internal/overlay/health"
	"github.com/BSVanon/Anvil/internal/overlay/v3engine"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/overlay"
)

// statusForSubmitError maps an engine.Submit error to the right HTTP status.
// Bad client input (unknown topic, malformed tx) is a 4xx — not a node fault —
// so callers get an actionable signal instead of an opaque 500. (Before this,
// every Submit error became a 500, which made a simple topic-name mismatch look
// like a node outage.)
func statusForSubmitError(err error) int {
	switch {
	case errors.Is(err, v3engine.ErrDeclaredStorageFull):
		return http.StatusInsufficientStorage
	case errors.Is(err, engine.ErrUnknownTopic):
		return http.StatusBadRequest // 400: caller submitted to a topic this node doesn't host
	case errors.Is(err, engine.ErrInvalidBeef), errors.Is(err, engine.ErrInvalidTransaction):
		return http.StatusUnprocessableEntity // 422: malformed / invalid transaction
	case errors.Is(err, context.DeadlineExceeded):
		return http.StatusGatewayTimeout // 504: admission outlasted the cap (pathological — admission is local)
	default:
		return http.StatusInternalServerError
	}
}

func writeTopicStorageFull(w http.ResponseWriter) {
	const description = "Declared topic storage quota is full."
	writeJSON(w, http.StatusInsufficientStorage, map[string]string{
		"status": "error", "code": "topic_storage_full", "description": description, "error": description,
	})
}

// canonicalToLegacySteak narrows the canonical overlay.Steak (uint32 +
// AncillaryTxids) into the legacy shape (int, no AncillaryTxids).
func canonicalToLegacySteak(s overlay.Steak) legacySteak {
	if s == nil {
		return nil
	}
	out := make(legacySteak, len(s))
	for topic, inst := range s {
		if inst == nil {
			out[topic] = nil
			continue
		}
		out[topic] = &legacyAdmittanceInstructions{
			OutputsToAdmit: uint32SliceToInt(inst.OutputsToAdmit),
			CoinsToRetain:  uint32SliceToInt(inst.CoinsToRetain),
			CoinsRemoved:   uint32SliceToInt(inst.CoinsRemoved),
		}
	}
	return out
}

func uint32SliceToInt(in []uint32) []int {
	if len(in) == 0 {
		return nil
	}
	out := make([]int, len(in))
	for i, v := range in {
		out[i] = int(v)
	}
	return out
}

// writeSyncHeaders emits the X-Overlay-* readiness headers describing this
// node's federation-sync state. It is a no-op when SyncStatus is unwired.
func (s *Shim) writeSyncHeaders(w http.ResponseWriter) {
	if s.SyncStatus == nil {
		return
	}
	st := s.SyncStatus()
	h := w.Header()
	h.Set("X-Overlay-Gasp-Enabled", strconv.FormatBool(st.GASPEnabled))
	h.Set("X-Overlay-Gasp-Initial-Sync-Done", strconv.FormatBool(st.GASPInitialDone))
	h.Set("X-Overlay-Gasp-Interval-Secs", strconv.Itoa(st.GASPIntervalSecs))
	if st.GASPLastSyncUnix > 0 {
		h.Set("X-Overlay-Gasp-Last-Sync-Unix", strconv.FormatInt(st.GASPLastSyncUnix, 10))
	}
}

func (s *Shim) ListTopics(w http.ResponseWriter, r *http.Request) {
	managers := s.Engine.ListTopicManagers()
	out := make(map[string]legacyListEntry, len(managers))
	for name, meta := range managers {
		out[name] = canonicalMetadataToLegacyEntry(meta)
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Shim) ListServices(w http.ResponseWriter, r *http.Request) {
	services := s.Engine.ListLookupServiceProviders()
	out := make(map[string]legacyListEntry, len(services))
	for name, meta := range services {
		entry := canonicalMetadataToLegacyEntry(meta)
		if topicList, ok := s.ServiceTopics[name]; ok {
			entry.Topics = topicList
		}
		out[name] = entry
	}
	writeJSON(w, http.StatusOK, out)
}

func canonicalMetadataToLegacyEntry(meta *overlay.MetaData) legacyListEntry {
	if meta == nil {
		return legacyListEntry{}
	}
	entry := legacyListEntry{
		Documentation: meta.Description,
		Metadata:      make(map[string]any),
	}
	if meta.Name != "" {
		entry.Metadata["name"] = meta.Name
	}
	if meta.Description != "" {
		entry.Metadata["description"] = meta.Description
	}
	if meta.Icon != "" {
		entry.Metadata["iconURL"] = meta.Icon
	}
	if meta.Version != "" {
		entry.Metadata["version"] = meta.Version
	}
	return entry
}

func writeJSON(w http.ResponseWriter, status int, body interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func logLegacyErrorDetail(status int, message string, err error) {
	if health.IsLoggedLookupError(err) {
		return
	}
	if status >= http.StatusInternalServerError {
		slog.Warn(message, "error", err)
		return
	}
	slog.Debug(message, "error", err)
}

// writeLegacyError preserves the legacy {"error": msg} envelope.
func writeLegacyError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}
