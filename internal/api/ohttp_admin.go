package api

import (
	"net/http"
	"time"

	"github.com/BSVanon/Anvil/internal/ohttpgateway"
)

type ohttpAdminStatus struct {
	Enabled       bool   `json:"enabled"`
	CurrentKeyID  *uint8 `json:"current_key_id,omitempty"`
	PreviousKeyID *uint8 `json:"previous_key_id,omitempty"`
	GraceEnd      string `json:"grace_end,omitempty"`
}

func ohttpStatusView(gateway *ohttpgateway.Gateway) ohttpAdminStatus {
	if gateway == nil {
		return ohttpAdminStatus{}
	}
	status := gateway.Status()
	current := status.CurrentID
	view := ohttpAdminStatus{Enabled: true, CurrentKeyID: &current, PreviousKeyID: status.PreviousID}
	if status.GraceEnd != nil {
		view.GraceEnd = status.GraceEnd.UTC().Format(time.RFC3339)
	}
	return view
}

func (s *Server) handleAdminOHTTP(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, ohttpStatusView(s.ohttpOrNil()))
}

func (s *Server) handleAdminOHTTPRotate(w http.ResponseWriter, r *http.Request) {
	if err := drainAdminBody(w, r); err != nil {
		writeAdminDecodeError(w, err, "invalid OHTTP rotation request")
		return
	}
	gateway := s.ohttpOrNil()
	if gateway == nil {
		writeCodedError(w, http.StatusNotFound, "ERR_OHTTP_DISABLED", "The OHTTP gateway is not enabled on this node.")
		return
	}
	if _, err := gateway.Rotate(); err != nil {
		writeCodedError(w, http.StatusInternalServerError, "ERR_OHTTP_ROTATION_FAILED", "The OHTTP key could not be rotated.")
		return
	}
	writeJSON(w, http.StatusOK, ohttpStatusView(gateway))
}
