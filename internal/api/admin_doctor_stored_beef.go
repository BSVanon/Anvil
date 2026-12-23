package api

import "github.com/BSVanon/Anvil/internal/doctor"

// adminDoctorStoredBEEFResults is the overlay.stored_beef row: the count of
// stored BEEF records a read since the node started could not decode. Such a
// record leaves storage looking healthy while every read of its outputs skips
// or fails. The row carries a count only, never a txid or content.
func (s *Server) adminDoctorStoredBEEFResults() []doctor.Result {
	const id = "overlay.stored_beef"
	count := s.admin.cfg.StoredBEEFUnreadable
	if count == nil {
		return []doctor.Result{{ID: id, Status: doctor.StatusSkipped, Code: doctor.CodeNotApplicable, Summary: "overlay storage is not running"}}
	}
	if n := count(); n > 0 {
		return []doctor.Result{{ID: id, Status: doctor.StatusWarn,
			Summary: "a stored BEEF record could not be decoded, so reads of its outputs skip or fail", Fields: map[string]any{"count": n}}}
	}
	return []doctor.Result{{ID: id, Status: doctor.StatusOK, Summary: "no stored BEEF record has failed to decode", Fields: map[string]any{"count": 0}}}
}
