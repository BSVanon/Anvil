package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/BSVanon/Anvil/internal/operatorview"
	"github.com/BSVanon/Anvil/internal/updatepolicy"
	"github.com/BSVanon/Anvil/internal/version"
	"github.com/BSVanon/Anvil/internal/withheld"
)

// The node's unit, as root last judged it, is the reason a PATCH is refused.
// Each error names one cause; unit_unrecognized also carries root's fixed
// reason through UpgradeUnitError.
var (
	ErrUpgradeUnitUnrecognized = errors.New("unit_unrecognized")
	ErrUpgradeUnitChanged      = errors.New("unit_changed")
	ErrUpgradeUnitUnchecked    = errors.New("unit_unchecked")
)

// UpgradeUnitError is a refusal with root's fixed reason, such as the unit
// property that differs.
type UpgradeUnitError struct {
	Cause  error
	Reason string
}

func (e *UpgradeUnitError) Error() string { return e.Cause.Error() }
func (e *UpgradeUnitError) Unwrap() error { return e.Cause }

var upgradeUnitMessages = map[error]string{
	ErrUpgradeUnitUnrecognized: "root did not recognize this node's unit; run 'sudo anvil doctor' to see why",
	ErrUpgradeUnitChanged:      "this node's unit changed since root last checked it; run 'sudo anvil doctor'",
	ErrUpgradeUnitUnchecked:    "root has not checked this node's unit; run 'sudo anvil doctor'",
}

var upgradeUnitCodes = map[error]string{
	ErrUpgradeUnitUnrecognized: "unit_unrecognized",
	ErrUpgradeUnitChanged:      "unit_changed",
	ErrUpgradeUnitUnchecked:    "unit_unchecked",
}

// writeUpgradeUnitRefusal answers 409 with the cause and a fixed message. It
// reports false when err is not a unit refusal.
func writeUpgradeUnitRefusal(w http.ResponseWriter, err error) bool {
	for _, cause := range []error{ErrUpgradeUnitUnrecognized, ErrUpgradeUnitChanged, ErrUpgradeUnitUnchecked} {
		if !errors.Is(err, cause) {
			continue
		}
		body := map[string]string{"error": upgradeUnitCodes[cause], "message": upgradeUnitMessages[cause]}
		var unitErr *UpgradeUnitError
		if cause == ErrUpgradeUnitUnrecognized && errors.As(err, &unitErr) && unitErr.Reason != "" {
			body["reason"] = updatepolicy.UnitRecognitionReason(unitErr.Reason)
		}
		writeJSON(w, http.StatusConflict, body)
		return true
	}
	return false
}

func (s *Server) handleAdminNode(w http.ResponseWriter, r *http.Request) {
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
		"warnings":       s.admin.recordedWarnings(),
		"withheld_sends": withheld.Snapshot(),
		"features":       s.features(),
		"traffic":        s.operatorTrafficView(), // every family, hourly buckets, earnings (traffic.go)
	}
	if restartNeeded := s.admin.cfg.RestartNeededKeys; restartNeeded != nil {
		if keys := restartNeeded(); len(keys) > 0 {
			response["restart_needed_keys"] = keys
			if due, ok := s.admin.restartScheduledAt(s.admin.now()); ok {
				response["restart_scheduled_at"] = due.Format(time.RFC3339)
			}
		}
	}
	if !hasScopedCall(r) {
		if rows := sidecarDiagnostics(s.sidecars); len(rows) != 0 {
			response["sidecars"] = rows
		}
	}
	if s.identityPub != "" {
		response["identity_key"] = s.identityPub
	}
	if s.gossipMgr != nil {
		topology := operatorview.FromManager(s.gossipMgr, 50)
		response["peers"] = topology.Peers
		response["recent_connections"] = topology.RecentConnections
		response["peer_classes"] = s.gossipMgr.ClassStats()
	}
	if s.admin.cfg.GoodNeighbour != nil {
		response["good_neighbour"] = s.admin.cfg.GoodNeighbour()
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
	s.launchRestart(first)
}

// launchRestart starts the daemon restart a moment later, so the answer that
// reports it can leave first. Only the caller that set restartPending passes
// first; POST /admin/restart and the settings self-restart share this path.
func (s *Server) launchRestart(first bool) {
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

type adminUpgradePatch struct {
	Enabled      *bool  `json:"enabled"`
	DelaySeconds *int64 `json:"delay_seconds"`
}

const upgradePatchAcceptedEffect = "Automatic installs that have not replaced the binary stop; an install that already replaced the binary finishes."

func (s *Server) handleAdminUpgradePatch(w http.ResponseWriter, r *http.Request) {
	if s.admin.cfg.UpgradePatch == nil {
		writeError(w, http.StatusServiceUnavailable, "upgrade control unavailable")
		return
	}
	patch, err := decodeAdminUpgradePatch(w, r)
	if err != nil {
		writeAdminDecodeError(w, err, "invalid upgrade patch")
		return
	}
	if patch.Enabled == nil && patch.DelaySeconds == nil {
		writeError(w, http.StatusBadRequest, "upgrade patch is empty")
		return
	}
	if patch.DelaySeconds != nil && (*patch.DelaySeconds < 0 || *patch.DelaySeconds > 2592000) {
		writeError(w, http.StatusBadRequest, "delay_seconds is outside the allowed range")
		return
	}
	if !s.lockAdminMutation(w, r) {
		return
	}
	status, err := s.admin.cfg.UpgradePatch(patch.Enabled, patch.DelaySeconds)
	s.admin.adminMu.Unlock()
	if err != nil {
		if writeUpgradeUnitRefusal(w, err) {
			return
		}
		writeError(w, http.StatusServiceUnavailable, "upgrade control unavailable")
		return
	}
	w.Header().Set("Automatic-Update-Effect", upgradePatchAcceptedEffect)
	writeJSON(w, http.StatusOK, status)
}

func decodeAdminUpgradePatch(w http.ResponseWriter, r *http.Request) (adminUpgradePatch, error) {
	var patch adminUpgradePatch
	r.Body = http.MaxBytesReader(w, r.Body, maxAdminJSONBody)
	decoder := json.NewDecoder(r.Body)
	token, err := decoder.Token()
	if err != nil || token != json.Delim('{') {
		return patch, errors.New("upgrade patch is not one JSON object")
	}
	seen := make(map[string]bool, 2)
	for decoder.More() {
		keyToken, err := decoder.Token()
		key, ok := keyToken.(string)
		if err != nil || !ok || seen[key] {
			return patch, errors.New("upgrade patch has an invalid or duplicate field")
		}
		seen[key] = true
		var raw json.RawMessage
		if err := decoder.Decode(&raw); err != nil {
			return patch, err
		}
		if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
			return patch, errors.New("upgrade patch has an invalid field value")
		}
		switch key {
		case "enabled":
			var value bool
			if err := json.Unmarshal(raw, &value); err != nil {
				return patch, err
			}
			patch.Enabled = &value
		case "delay_seconds":
			var value int64
			if err := json.Unmarshal(raw, &value); err != nil {
				return patch, err
			}
			patch.DelaySeconds = &value
		default:
			return patch, errors.New("upgrade patch has an unknown field")
		}
	}
	if _, err := decoder.Token(); err != nil {
		return patch, err
	}
	if _, err := decoder.Token(); err != io.EOF {
		return patch, errors.New("upgrade patch has trailing data")
	}
	return patch, nil
}
