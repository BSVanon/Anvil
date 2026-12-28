package api

import (
	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/gateway"
)

func (s *Server) adminDoctorSiteConfigResults() []doctor.Result {
	reporter, ok := s.gatewayScopeReporter.(interface {
		SiteConfigDiagnostics() []gateway.SiteConfigDiagnostic
	})
	if !ok {
		return nil
	}
	diagnostics := reporter.SiteConfigDiagnostics()
	results := make([]doctor.Result, 0, len(diagnostics))
	for _, diagnostic := range diagnostics {
		fields := map[string]any{"code": diagnostic.Code, "count": diagnostic.Count}
		if diagnostic.Host != "" {
			fields["host"] = diagnostic.Host
		}
		results = append(results, doctor.Result{
			ID: doctor.GatewaySiteConfigID, Status: doctor.StatusWarn, Fields: fields,
			Summary: "site config needs attention",
		})
	}
	return results
}
