package api

import (
	"net/http"
	"strings"

	"github.com/BSVanon/Anvil/internal/push"
)

// Operator view and removal of native web push devices: GET /admin/push and
// POST /admin/push/remove, with CLI parity in `anvil push list|remove`. A
// device is orphaned when its scope is a capability queue that is no longer
// live (revoked, expired or deleted): its pushes can never fire. The view
// holds the endpoint's origin only, never the endpoint or a key.

type adminPushDevice struct {
	push.AdminDevice
	Orphan bool `json:"orphan"`
}

type adminPushRemove struct {
	Owner    string `json:"owner,omitempty"`
	DeviceID string `json:"deviceId,omitempty"`
	Orphans  bool   `json:"orphans,omitempty"`
}

// adminPushDevices lists every device with its orphan flag.
func (s *Server) adminPushDevices(hub *push.Hub) []adminPushDevice {
	devices := hub.Store().AdminList()
	live := map[string]map[string]bool{} // owner -> live queue IDs
	out := make([]adminPushDevice, 0, len(devices))
	for _, device := range devices {
		item := adminPushDevice{AdminDevice: device}
		if device.Scope.Kind == push.ScopeQueue {
			if store := s.queueStore(); store != nil {
				if _, seen := live[device.Owner]; !seen {
					live[device.Owner] = map[string]bool{}
					if views, err := store.List(device.Owner); err == nil {
						for _, v := range views {
							live[device.Owner][v.ID] = v.RevokedAt == 0 && !v.Expired
						}
					} else {
						live[device.Owner] = nil // unreadable: no device of this owner is called an orphan
					}
				}
				if known := live[device.Owner]; known != nil {
					item.Orphan = !known[device.Scope.Name]
				}
			}
		}
		out = append(out, item)
	}
	return out
}

func (s *Server) handleAdminPush(w http.ResponseWriter, r *http.Request) {
	hub := s.pushHub()
	if hub == nil {
		writeCodedError(w, http.StatusNotFound, "ERR_PUSH_DISABLED", "Web push is not enabled on this node.")
		return
	}
	devices := s.adminPushDevices(hub)
	orphans := 0
	for _, device := range devices {
		if device.Orphan {
			orphans++
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"devices": devices, "count": len(devices), "orphans": orphans})
}

func (s *Server) handleAdminPushRemove(w http.ResponseWriter, r *http.Request) {
	var target adminPushRemove
	if err := decodeAdminJSON(w, r, &target); err != nil {
		writeAdminDecodeError(w, err, "invalid push target")
		return
	}
	target.Owner = strings.ToLower(target.Owner)
	single := target.Owner != "" || target.DeviceID != ""
	if target.Orphans == single || (single && (target.Owner == "" || target.DeviceID == "")) {
		writeError(w, http.StatusBadRequest, "name one device (owner and deviceId) or set orphans")
		return
	}
	if !s.lockAdminMutation(w, r) {
		return
	}
	defer s.admin.adminMu.Unlock()
	hub := s.pushHub()
	if hub == nil {
		writeCodedError(w, http.StatusNotFound, "ERR_PUSH_DISABLED", "Web push is not enabled on this node.")
		return
	}
	victims := []push.AdminDevice{{Owner: target.Owner, Device: push.Device{DeviceID: target.DeviceID}}}
	if target.Orphans {
		victims = victims[:0]
		for _, device := range s.adminPushDevices(hub) {
			if device.Orphan {
				victims = append(victims, device.AdminDevice)
			}
		}
	}
	removed, err := removeAdminPushDevices(hub, victims)
	if err != nil {
		s.logger.Error("admin push remove failed")
		writeCodedError(w, http.StatusInternalServerError, "ERR_INTERNAL", "The device could not be removed.")
		return
	}
	if !target.Orphans && removed == 0 {
		writeCodedError(w, http.StatusNotFound, "ERR_DEVICE_NOT_FOUND", "No device with that owner and ID exists on this node.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "success", "removed": removed})
}

// removeAdminPushDevices deletes each victim only while it is still the
// subscription the operator's list showed, so a device re-registered since the
// list survives. It returns how many were removed.
func removeAdminPushDevices(hub *push.Hub, victims []push.AdminDevice) (int, error) {
	removed := 0
	for _, victim := range victims {
		gone, err := hub.Store().DeleteSeen(victim)
		if err != nil {
			return removed, err
		}
		if gone {
			hub.Forget(victim.Owner, victim.DeviceID)
			removed++
		}
	}
	return removed, nil
}
