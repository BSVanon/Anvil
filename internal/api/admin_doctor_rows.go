package api

import (
	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/headers"
)

func (s *Server) overlayCompletionCount(topics ...string) int {
	if s.admin != nil && s.admin.cfg.TopicCompletion != nil {
		return s.admin.cfg.TopicCompletion.OwedCount(topics...)
	}
	return 0
}

func (s *Server) beginOverlayCompletionSnapshot() func() (int, bool, bool) {
	if s.admin != nil && s.admin.cfg.TopicCompletion != nil {
		return s.admin.cfg.TopicCompletion.BeginCompletionSnapshot()
	}
	return func() (int, bool, bool) { return 0, true, true }
}

func (s *Server) beginOverlayCompletionStatus() func() (int, int, bool, bool) {
	if s.admin != nil {
		if source, ok := s.admin.cfg.TopicCompletion.(interface {
			BeginCompletionStatus() func() (int, int, bool, bool)
		}); ok {
			return source.BeginCompletionStatus()
		}
	}
	snapshot := s.beginOverlayCompletionSnapshot()
	return func() (int, int, bool, bool) {
		count, readable, current := snapshot()
		return count, 0, readable, current
	}
}

func (s *Server) adminDoctorDeclaredReindexResults() []doctor.Result {
	if len(s.admin.cfg.TopicBoot.Loaded) == 0 {
		return []doctor.Result{{
			ID: "overlay.declared_reindex", Status: doctor.StatusSkipped, Code: doctor.CodeNotConfigured,
			Summary: "no declared topic is loaded",
		}}
	}
	if s.admin.cfg.TopicHealth == nil {
		return []doctor.Result{{
			ID: "overlay.declared_reindex", Status: doctor.StatusSkipped, Code: doctor.CodeUnavailable,
			Summary: "declared topic health is unavailable",
		}}
	}
	_, abandoned, available := s.overlayAbandonmentSummary(true)
	if !available && s.admin.cfg.TopicCompletion != nil {
		return []doctor.Result{{
			ID: "overlay.declared_reindex", Status: doctor.StatusWarn, Code: doctor.CodeAbandonmentCountUnavailable,
			Summary: doctor.AbandonmentCountUnavailableSummary,
		}}
	}
	topics := s.declaredReindexSuggestions(s.admin.cfg.TopicHealth.Snapshot().DeclaredReindexSuggested, abandoned)
	if len(topics) == 0 {
		return []doctor.Result{{ID: "overlay.declared_reindex", Status: doctor.StatusOK, Summary: "declared indexes are current"}}
	}
	results := make([]doctor.Result, 0, len(topics))
	for _, topic := range topics {
		results = append(results, doctor.Result{
			ID: "overlay.declared_reindex", Status: doctor.StatusWarn, Code: doctor.CodeDeclaredReindexRequired,
			Summary: "a declared topic needs reindexing", Fields: map[string]any{"topic": topic},
		})
	}
	return results
}

func (s *Server) adminDoctorHeaderResults() []doctor.Result {
	results := make([]doctor.Result, 0, 3)
	if source, ok := s.headerStore.(interface {
		CheckpointStatus() headers.CheckpointStatus
	}); ok {
		state := source.CheckpointStatus()
		status, summary := doctor.StatusOK, "header checkpoint is consistent"
		switch state.State {
		case headers.CheckpointNotReached:
			status, summary = doctor.StatusSkipped, "header checkpoint has not been reached"
		case headers.CheckpointMismatch, headers.CheckpointUnreadable:
			status, summary = doctor.StatusFail, "header checkpoint integrity failed"
		}
		results = append(results, doctor.Result{ID: "headers.checkpoint", Status: status, Summary: summary})
	}
	if source, ok := s.headerStore.(interface{ RulesStatus() headers.RulesStatus }); ok {
		state := source.RulesStatus()
		rulesStatus, rulesSummary := doctor.StatusOK, "stored headers have no rule damage"
		prevStatus, prevSummary := doctor.StatusOK, "stored header links are consistent"
		if state.Damage != nil {
			rulesStatus, rulesSummary = doctor.StatusFail, "stored header rule damage was detected"
			if state.Damage.Kind == "unlinked" {
				prevStatus, prevSummary = doctor.StatusFail, "a stored previous-hash link is inconsistent"
			}
		}
		results = append(results,
			doctor.Result{ID: "headers.rules_damage", Status: rulesStatus, Summary: rulesSummary},
			doctor.Result{ID: "headers.prev_hash_mismatch", Status: prevStatus, Summary: prevSummary},
		)
	}
	return results
}
