package api

import (
	"errors"
	"maps"
	"net/http"
	"slices"

	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/overlay/overlayctx"
	"github.com/BSVanon/Anvil/internal/overlay/storage"
)

// OverlayCompletionRepair is the operator view of unresolved entries.
type OverlayCompletionRepair struct {
	Abandoned []storage.Abandonment `json:"abandoned"`
}

const OverlayCompletionRepairBusyCode = "overlay_completion_repair_busy"

func (s *Server) handleAdminOverlayCompletion(w http.ResponseWriter, r *http.Request) {
	if hasScopedCall(r) {
		writeError(w, http.StatusForbidden, "forbidden")
		return
	}
	store, ok := s.admin.cfg.TopicCompletion.(interface {
		Abandonments() ([]storage.Abandonment, error)
	})
	repair := s.admin.cfg.RepairOverlayCompletion
	if !ok || (r.Method == http.MethodPost && repair == nil) {
		writeError(w, http.StatusServiceUnavailable, "overlay completion unavailable")
		return
	}
	if r.Method == http.MethodPost {
		if !s.lockAdminMutation(w, r) {
			return
		}
		s.admin.adminMu.Unlock()
		if err := repair(r.Context()); err != nil {
			if errors.Is(err, overlayctx.ErrCompletionRepairBusy) {
				writeCodedError(w, http.StatusServiceUnavailable, OverlayCompletionRepairBusyCode, "overlay index completion repair busy, retry")
				return
			}
			writeError(w, http.StatusServiceUnavailable, "overlay completion repair unavailable")
			return
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	entries, err := store.Abandonments()
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "overlay completion list unavailable")
		return
	}
	writeJSON(w, http.StatusOK, OverlayCompletionRepair{Abandoned: append([]storage.Abandonment{}, entries...)})
}

func (s *Server) overlayAbandonmentSummary(includeTopics bool) (int, map[string]int, bool) {
	if s.admin != nil {
		if store, ok := s.admin.cfg.TopicCompletion.(interface {
			ActiveAbandonmentCounts(...string) (int, map[string]int, error)
		}); ok {
			var topics []string
			if includeTopics {
				for _, topic := range s.admin.cfg.TopicBoot.Loaded {
					topics = append(topics, topic.Manager)
				}
			}
			total, counts, err := store.ActiveAbandonmentCounts(topics...)
			return total, counts, err == nil
		}
	}
	return 0, nil, false
}

func (s *Server) declaredReindexSuggestions(existing []string, abandoned map[string]int) []string {
	if s.admin == nil {
		return existing
	}
	topics := make(map[string]struct{})
	for _, topic := range existing {
		topics[topic] = struct{}{}
	}
	for _, topic := range s.admin.cfg.TopicBoot.Loaded {
		if abandoned[topic.Manager] > 0 {
			topics[topic.Manager] = struct{}{}
		}
	}
	return slices.Sorted(maps.Keys(topics))
}

func (s *Server) overlayCompletionDoctorRow() doctor.Result {
	count, legacy, available := s.overlayAbandonmentCount()
	if !available {
		return doctor.IndexCompletionAbandonmentUnreadableResult()
	}
	if source, ok := s.admin.cfg.TopicCompletion.(interface {
		CompletionDamageKinds() (bool, bool, bool, error)
	}); ok && count > 0 {
		primary, declared, bookkeeping, err := source.CompletionDamageKinds()
		if err == nil {
			return doctor.IndexCompletionDamageResult(count, legacy, primary, declared, bookkeeping)
		}
	}
	return doctor.IndexCompletionAbandonmentResult(count, legacy)
}
