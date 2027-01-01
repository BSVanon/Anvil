package api

import (
	"fmt"

	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/overlay/health"
	"github.com/BSVanon/Anvil/internal/overlay/overlayctx"
)

// HealthCheck is a named subsystem health probe; an empty result is healthy.
type HealthCheck struct {
	Name         string
	Check        func() string
	OperatorOnly bool
}

// RegisterHealthCheck adds a subsystem probe evaluated on every public status request.
func (s *Server) RegisterHealthCheck(name string, check func() string) {
	s.healthChecks = append(s.healthChecks, HealthCheck{Name: name, Check: check})
}

// RegisterOperatorHealthCheck adds a probe visible only through authenticated operator health.
func (s *Server) RegisterOperatorHealthCheck(name string, check func() string) {
	s.healthChecks = append(s.healthChecks, HealthCheck{Name: name, Check: check, OperatorOnly: true})
}

type publicOverlayHealth struct {
	health.Snapshot
	DeclaredReindexCount     int                     `json:"declared_reindex_suggested,omitempty"`
	IndexCompletionAbandoned int                     `json:"index_completion_abandoned,omitempty"`
	IdentityEvidence         *publicIdentityEvidence `json:"identity_evidence,omitempty"`
	IdentityIndex            *publicIdentityIndex    `json:"identity_index,omitempty"`
}

// publicIdentityEvidence carries only the evidence latch state on the public
// status route; the outcome and durable counts stay on operator surfaces.
type publicIdentityEvidence struct {
	State string `json:"state"`
}

type publicIdentityIndex struct {
	Ready bool `json:"ready"`
}

func (s *Server) overlayLookupHealth() (publicOverlayHealth, []string) {
	snapshot := publicOverlayHealth{Snapshot: health.Default.Snapshot()}
	if s.admin != nil && s.admin.cfg.IdentityEvidenceState != nil {
		snapshot.IdentityEvidence = &publicIdentityEvidence{State: s.admin.cfg.IdentityEvidenceState()}
	}
	if s.admin != nil && s.admin.cfg.IdentityIndexReady != nil {
		snapshot.IdentityIndex = &publicIdentityIndex{Ready: s.admin.cfg.IdentityIndexReady()}
	}
	total, abandoned, available := s.overlayAbandonmentSummary(true)
	snapshot.DeclaredReindexCount = len(s.declaredReindexSuggestions(snapshot.DeclaredReindexSuggested, abandoned))
	count, readable, _ := s.beginOverlayCompletionSnapshot()()
	snapshot.IndexCompletionPending = count
	var warnings []string
	if !readable {
		warnings = append(warnings, overlayctx.IndexCompletionUnreadable)
	} else if count > 0 {
		warnings = append(warnings, fmt.Sprintf("%s (%d)", overlayctx.IndexCompletionPending, count))
	}
	if available {
		snapshot.IndexCompletionAbandoned = total
		if total > 0 {
			warnings = append(warnings, fmt.Sprintf("%s (%d)", doctor.IndexCompletionAbandonedSummary, total))
		}
	} else if s.admin != nil && s.admin.cfg.TopicCompletion != nil {
		warnings = append(warnings, doctor.AbandonmentCountUnavailableSummary)
	}
	return snapshot, warnings
}

func (s *Server) overlayAbandonmentCount() (int, int, bool) {
	total, _, available := s.overlayAbandonmentSummary(false)
	if !available {
		return 0, 0, false
	}
	store, ok := s.admin.cfg.TopicCompletion.(interface{ LegacyWithoutBEEFCount() (int, error) })
	if !ok {
		return 0, 0, false
	}
	legacyWithoutBEEF, err := store.LegacyWithoutBEEFCount()
	return total, legacyWithoutBEEF, err == nil
}
