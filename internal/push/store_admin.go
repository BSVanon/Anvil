package push

import "sort"

// AdminDevice is the operator's view of one subscription: whose it is and what
// it wakes for. It never holds the endpoint, a key or the node's own key.
type AdminDevice struct {
	Owner string `json:"owner"`
	Device
}

// AdminList returns every subscription on the node, ordered by owner, then
// oldest first.
func (s *Store) AdminList() []AdminDevice {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]AdminDevice, 0, s.total)
	for owner, devices := range s.subs {
		views := make([]Device, 0, len(devices))
		for _, e := range devices {
			views = append(views, deviceView(e))
		}
		sortDevices(views)
		for _, view := range views {
			out = append(out, AdminDevice{Owner: owner, Device: view})
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Owner < out[j].Owner })
	return out
}

// deviceView is the owner-facing view of one stored subscription.
func deviceView(e *entry) Device {
	origin, _ := CheckEndpoint(e.sub.Endpoint)
	return Device{
		DeviceID: e.sub.DeviceID, Platform: "web", Scope: e.sub.Scope,
		CreatedAt: e.sub.CreatedAt, LastUsed: e.lastUsed, EndpointOrigin: origin,
	}
}
