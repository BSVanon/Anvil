package messaging

import (
	"encoding/json"
	"sort"

	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/syndtr/goleveldb/leveldb"
)

// PrivateHomeRoute is the bounded union of recent signed home sets and its
// provenance. It remains protected long enough to route release, revocation
// and acknowledgement anti-entropy after the live claim is gone.
type PrivateHomeRoute struct {
	Homes       []string                  `json:"homes"`
	EgressFloor envelope.EgressFloor      `json:"egressFloor,omitempty"`
	History     []PrivateHomeRouteVersion `json:"history,omitempty"`
}

// PrivateHomeRouteVersion preserves ordering while the public Homes field
// remains compatible with stores written before bounded route history.
type PrivateHomeRouteVersion struct {
	IssuedAt int64    `json:"issuedAt"`
	Homes    []string `json:"homes"`
}

func (s *PrivateHomeStore) addHomePeerRefs(record PrivateHomeRecord) {
	if s.ownIdentity == "" || !containsPrivateHome(record.Homes, s.ownIdentity) {
		return
	}
	for _, peer := range record.Homes {
		if peer != s.ownIdentity {
			s.homePeerRefs[peer]++
		}
	}
}

func (s *PrivateHomeStore) removeHomePeerRefs(record PrivateHomeRecord) {
	if s.ownIdentity == "" || !containsPrivateHome(record.Homes, s.ownIdentity) {
		return
	}
	for _, peer := range record.Homes {
		if peer == s.ownIdentity {
			continue
		}
		if s.homePeerRefs[peer] <= 1 {
			delete(s.homePeerRefs, peer)
		} else {
			s.homePeerRefs[peer]--
		}
	}
}

func containsPrivateHome(homes []string, identity string) bool {
	for _, home := range homes {
		if home == identity {
			return true
		}
	}
	return false
}

// HomePeers returns the distinct other homes this node should retain.
func (s *PrivateHomeStore) HomePeers() []string {
	if s == nil || s.messages == nil {
		return nil
	}
	s.messages.writeMu.Lock()
	defer s.messages.writeMu.Unlock()
	if s.prepareLocked() != nil {
		return nil
	}
	peers := make([]string, 0, len(s.homePeerRefs))
	for peer := range s.homePeerRefs {
		peers = append(peers, peer)
	}
	sort.Strings(peers)
	return peers
}

// RoutingHomes returns the last signed home set for a member. It survives a
// release or trusted revocation long enough to route reconnect anti-entropy.
func (s *PrivateHomeStore) RoutingHomes(member string) ([]string, error) {
	route, err := s.RoutingHomesWithFloor(member)
	return route.Homes, err
}

// RoutingHomesWithFloor returns the protected last signed route.
func (s *PrivateHomeStore) RoutingHomesWithFloor(member string) (PrivateHomeRoute, error) {
	if s == nil || s.messages == nil {
		return PrivateHomeRoute{}, nil
	}
	raw, err := s.messages.db.Get(privateHomeRouteKey(member), nil)
	if err == leveldb.ErrNotFound {
		return PrivateHomeRoute{}, nil
	}
	if err != nil {
		return PrivateHomeRoute{}, err
	}
	var route PrivateHomeRoute
	if err := json.Unmarshal(raw, &route); err == nil && route.Homes != nil {
		route.EgressFloor = normalizePrivateHomeFloor(route.EgressFloor, envelope.EgressMembersOnly)
		return route, nil
	}
	if err := json.Unmarshal(raw, &route.Homes); err != nil {
		return PrivateHomeRoute{}, err
	}
	route.EgressFloor = envelope.EgressMembersOnly
	return route, nil
}

func privateHomeRouteKey(member string) []byte {
	return append(append([]byte(nil), privateHomeRoutePrefix...), member...)
}
