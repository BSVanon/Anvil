package push

import "sort"

// AdminDevice is the operator's view of one subscription: whose it is and what
// it wakes for. It never holds the endpoint, a key or the node's own key.
type AdminDevice struct {
	Owner string `json:"owner"`
	Device
	sub *Subscription // the stored subscription this view was taken from
}

// DeleteSeen removes the subscription an AdminList view was taken from, only
// while it is still that one: a device the owner registered again since the
// list is left alone. A view built by hand, with no stored subscription behind
// it, falls back to Delete.
func (s *Store) DeleteSeen(d AdminDevice) (bool, error) {
	if d.sub == nil {
		return s.Delete(d.Owner, d.DeviceID)
	}
	return s.DeleteIf(d.sub)
}

// AdminList returns every subscription on the node, ordered by owner, then
// oldest first.
func (s *Store) AdminList() []AdminDevice {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]AdminDevice, 0, s.total)
	for owner, devices := range s.subs {
		views := make([]Device, 0, len(devices))
		seen := make(map[string]*Subscription, len(devices))
		for _, e := range devices {
			views = append(views, deviceView(e))
			seen[e.sub.DeviceID] = e.sub
		}
		sortDevices(views)
		for _, view := range views {
			out = append(out, AdminDevice{Owner: owner, Device: view, sub: seen[view.DeviceID]})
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
