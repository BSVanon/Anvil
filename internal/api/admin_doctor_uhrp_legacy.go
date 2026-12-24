package api

import "github.com/BSVanon/Anvil/internal/doctor"

// adminDoctorUHRPLegacyResults is the overlay.uhrp_legacy row: how many current
// submits since the node started admitted a legacy OP_RETURN UHRP advert. It
// is always ok (an info row: it never warns or fails, so the alert webhook is
// not triggered by it) and carries a count only, never a txid or content.
func (s *Server) adminDoctorUHRPLegacyResults() []doctor.Result {
	const id = doctor.UHRPLegacyID
	count := s.admin.cfg.UHRPLegacySubmits
	if count == nil {
		return []doctor.Result{{ID: id, Status: doctor.StatusSkipped, Code: doctor.CodeNotApplicable}}
	}
	return []doctor.Result{{ID: id, Status: doctor.StatusOK, Fields: map[string]any{"legacy_submits": count()}}}
}
