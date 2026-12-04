package api

import "github.com/BSVanon/Anvil/internal/doctor"

// maxDoctorRepeatedTemplates bounds the repeated templates a doctor report lists.
const maxDoctorRepeatedTemplates = 10

func (s *Server) adminDoctorGoodNeighbourResults() []doctor.Result {
	if s.admin.cfg.GoodNeighbour == nil {
		return nil
	}
	state := s.admin.cfg.GoodNeighbour()
	status := doctor.StatusOK
	if state.LimitTripped || state.DuplicateAdverts > 0 || state.RefusalAlert {
		status = doctor.StatusFail
	}
	results := []doctor.Result{{ID: "good_neighbour.outbound", Status: status, Fields: map[string]any{
		"duplicates": int(state.DuplicateAdverts), "limit_tripped": state.LimitTripped, "refusal_alert": state.RefusalAlert,
	}}}
	if !state.RepeatedSuppressed {
		return results
	}
	listed := state.RepeatedTemplates
	if len(listed) > maxDoctorRepeatedTemplates {
		listed = listed[:maxDoctorRepeatedTemplates]
	}
	for _, line := range listed {
		results = append(results, doctor.Result{ID: "good_neighbour.repeated_logs", Status: doctor.StatusWarn, Fields: map[string]any{
			"template": line.Template, "count": line.Count,
		}})
	}
	if len(listed) == 0 {
		results = append(results, doctor.Result{ID: "good_neighbour.repeated_logs", Status: doctor.StatusWarn, Fields: map[string]any{"count": 0}})
	}
	return results
}
