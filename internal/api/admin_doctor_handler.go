package api

import (
	"context"
	"net/http"

	"github.com/BSVanon/Anvil/internal/doctor"
)

func (s *Server) handleAdminDoctor(w http.ResponseWriter, r *http.Request) {
	report, checks, completion := s.prepareAdminDoctor(r.Context(), hasScopedCall(r))
	configWarnings := s.admin.recordedConfigWarnings()
	runtimeWarnings := s.admin.recordedRuntimeWarnings()
	report.ApplyIndexCompletion(completion())
	writeJSON(w, http.StatusOK, map[string]any{
		"healthy":          report.Healthy,
		"checks":           checks,
		"config_warnings":  configWarnings,
		"runtime_warnings": runtimeWarnings,
		"generated_at":     report.GeneratedAt,
		"results":          report.Results,
	})
}

// DoctorResults returns the full operator doctor rows, the same collection
// GET /admin/doctor serves. The ops alert features read it on their own timer.
func (s *Server) DoctorResults(ctx context.Context) []doctor.Result {
	report, _ := s.collectAdminDoctor(ctx, false)
	return report.Results
}
