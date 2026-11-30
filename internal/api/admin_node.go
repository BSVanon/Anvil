package api

import (
	"net/http"
	"time"

	"github.com/BSVanon/Anvil/internal/version"
)

func (s *Server) handleAdminNode(w http.ResponseWriter, _ *http.Request) {
	response := map[string]any{
		"version":            version.Version,
		"mode":               s.admin.cfg.Mode,
		"name":               s.nodeName,
		"operator_keys":      s.admin.keys(),
		"restart_pending":    s.admin.restartPending.Load(),
		"peers":              []any{},
		"recent_connections": []any{},
		"peer_classes":       []any{},
		"operator_auth": map[string]bool{
			"brc31_available": s.nodeWallet != nil,
			"token_available": s.authToken != "",
		},
		"warnings": s.admin.recordedWarnings(),
	}
	if s.identityPub != "" {
		response["identity_key"] = s.identityPub
	}
	if s.gossipMgr != nil {
		response["peers"] = s.gossipMgr.OperatorPeerList()
		response["recent_connections"] = s.gossipMgr.RecentConnections(50)
		response["peer_classes"] = s.gossipMgr.ClassStats()
	}
	writeJSON(w, http.StatusOK, response)
}

func (s *Server) handleAdminRestart(w http.ResponseWriter, r *http.Request) {
	if err := drainAdminBody(w, r); err != nil {
		writeAdminDecodeError(w, err, "invalid restart request")
		return
	}
	if !s.lockAdminMutation(w, r) {
		return
	}
	first := s.admin.restartPending.CompareAndSwap(false, true)
	s.admin.adminMu.Unlock()
	writeJSON(w, http.StatusAccepted, map[string]any{"status": "accepted", "restart_pending": true})
	if first && s.admin.cfg.Restart != nil {
		restart := s.admin.cfg.Restart
		go func() {
			time.Sleep(50 * time.Millisecond)
			restart()
		}()
	}
}

func (s *Server) handleAdminUpgrade(w http.ResponseWriter, _ *http.Request) {
	if s.admin.cfg.UpgradeStatus == nil {
		writeError(w, http.StatusServiceUnavailable, "upgrade status unavailable")
		return
	}
	status, err := s.admin.cfg.UpgradeStatus()
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "upgrade status unavailable")
		return
	}
	writeJSON(w, http.StatusOK, status)
}

func (s *Server) handleAdminDoctor(w http.ResponseWriter, _ *http.Request) {
	type check struct {
		Name    string `json:"name"`
		Healthy bool   `json:"healthy"`
		Message string `json:"message,omitempty"`
	}
	checks := make([]check, 0, len(s.healthChecks))
	healthy := true
	for _, probe := range s.healthChecks {
		message := probe.Check()
		ok := message == ""
		healthy = healthy && ok
		checks = append(checks, check{Name: probe.Name, Healthy: ok, Message: message})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"healthy": healthy, "checks": checks,
		"config_warnings":  s.admin.recordedConfigWarnings(),
		"runtime_warnings": s.admin.recordedRuntimeWarnings(),
	})
}
