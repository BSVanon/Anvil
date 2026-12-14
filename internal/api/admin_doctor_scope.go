package api

import (
	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/gateway"
)

// SetAdminScopeTruncations connects both live gateway scope caches to doctor.
func (s *Server) SetAdminScopeTruncations(provider func() []gateway.ScopeTruncation) {
	s.admin.doctorMu.Lock()
	s.admin.doctorScopeTruncations = provider
	s.admin.doctorMu.Unlock()
}

func (s *Server) adminDoctorScopeResults() []doctor.Result {
	s.admin.doctorMu.RLock()
	provider := s.admin.doctorScopeTruncations
	s.admin.doctorMu.RUnlock()
	if provider == nil {
		return nil
	}
	truncated := provider()
	if len(truncated) == 0 {
		return []doctor.Result{{ID: "gateway.scope_truncated", Status: doctor.StatusOK}}
	}
	results := make([]doctor.Result, 0, len(truncated))
	for _, item := range truncated {
		results = append(results, doctor.Result{ID: "gateway.scope_truncated", Status: doctor.StatusWarn, Fields: map[string]any{
			"origin": item.Origin, "limit": item.Limit, "value": item.Value,
		}})
	}
	return results
}
