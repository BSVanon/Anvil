package api

import "github.com/BSVanon/Anvil/internal/doctor"

func (s *Server) adminDoctorDeclaredQuotaResults() []doctor.Result {
	const id = "overlay.declared_quota"
	if len(s.admin.cfg.TopicBoot.Loaded) == 0 {
		return []doctor.Result{{ID: id, Status: doctor.StatusSkipped, Code: doctor.CodeNotConfigured, Summary: "no declared topic is loaded"}}
	}
	quotas, ok := s.admin.cfg.TopicHealth.DeclaredQuotas()
	if !ok {
		return []doctor.Result{{ID: id, Status: doctor.StatusSkipped, Code: doctor.CodeUnavailable, Summary: "declared topic storage is unavailable"}}
	}
	var results []doctor.Result
	for _, quota := range quotas {
		fields := map[string]any{"topic": quota.Topic}
		switch {
		case quota.QuotaBytes <= 0:
		case !quota.Counted:
			results = append(results, doctor.Result{ID: id, Status: doctor.StatusSkipped, Code: doctor.CodeUnavailable,
				Summary: "a declared topic's stored size is not counted", Fields: fields})
		case quota.OverQuota():
			results = append(results, doctor.Result{ID: id, Status: doctor.StatusWarn,
				Summary: "a declared topic is at or over its stored-bytes quota and refuses new admissions", Fields: fields})
		}
	}
	if len(results) == 0 {
		return []doctor.Result{{ID: id, Status: doctor.StatusOK, Summary: "declared topics are under their stored-bytes quota"}}
	}
	return results
}
