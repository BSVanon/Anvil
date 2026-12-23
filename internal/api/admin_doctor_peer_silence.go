package api

import "github.com/BSVanon/Anvil/internal/doctor"

// adminDoctorPeerSilenceResults is the mesh.peer_silence row for the peers in
// ops.watch_peers. It is absent when none is watched, and skipped (not_applicable)
// when a list is set but the node runs no mesh. The row names identity
// keys the operator configured, so it exists only on the operator report.
func (s *Server) adminDoctorPeerSilenceResults() []doctor.Result {
	if s.gossipMgr == nil {
		if !s.admin.cfg.PeerWatchWanted {
			return nil
		}
		// A list is set but this node runs no mesh, so nothing can be seen.
		return []doctor.Result{{ID: doctor.PeerSilenceID, Status: doctor.StatusSkipped, Code: doctor.CodeNotApplicable}}
	}
	view, watching := s.gossipMgr.WatchedPeerSilence()
	if !watching {
		return nil
	}
	status := doctor.StatusOK
	if len(view.Silent) > 0 {
		status = doctor.StatusWarn
	}
	fields := map[string]any{"watched": view.Watched, "silent": len(view.Silent)}
	if len(view.Silent) > 0 {
		fields["silent_peers"] = view.Silent
	}
	return []doctor.Result{{
		ID: doctor.PeerSilenceID, Status: status,
		Summary: "watched mesh peers are checked for silence",
		Fields:  fields,
	}}
}
