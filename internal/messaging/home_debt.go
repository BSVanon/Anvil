package messaging

import (
	"encoding/json"

	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/syndtr/goleveldb/leveldb/util"
)

// ForEachRoutingHomeRoute visits durable signed route history, including
// releases and revocations whose current claim is no longer live.
func (s *PrivateHomeStore) ForEachRoutingHomeRoute(fn func(string, PrivateHomeRoute) error) error {
	if s == nil || s.messages == nil || fn == nil {
		return nil
	}
	s.messages.writeMu.Lock()
	if err := s.prepareLocked(); err != nil {
		s.messages.writeMu.Unlock()
		return err
	}
	s.messages.writeMu.Unlock()
	iter := s.messages.db.NewIterator(util.BytesPrefix(privateHomeRoutePrefix), nil)
	defer iter.Release()
	for iter.Next() {
		member := string(iter.Key()[len(privateHomeRoutePrefix):])
		var route PrivateHomeRoute
		if json.Unmarshal(iter.Value(), &route) != nil || len(route.Homes) == 0 {
			var homes []string
			if json.Unmarshal(iter.Value(), &homes) != nil {
				continue
			}
			route.Homes = homes
		}
		route.EgressFloor = normalizePrivateHomeFloor(route.EgressFloor, envelope.EgressMembersOnly)
		if err := fn(member, route); err != nil {
			return err
		}
	}
	return iter.Error()
}

// ForEachProtectedAcknowledgementRoute visits durable acknowledgement debt
// without requiring the owner's current home record to remain live.
func (s *Store) ForEachProtectedAcknowledgementRoute(fn func(string, AcknowledgementRoute) error) error {
	if s == nil || fn == nil {
		return nil
	}
	s.expireAckTombstones()
	iter := s.db.NewIterator(util.BytesPrefix(prefixAckHomes), nil)
	defer iter.Release()
	for iter.Next() {
		recipient, messageID, ok := splitAckHomesKey(iter.Key())
		if !ok || messageID != "" {
			continue
		}
		var route AcknowledgementRoute
		if json.Unmarshal(iter.Value(), &route) != nil || len(route.Homes) == 0 {
			continue
		}
		route.Homes = normalizedAckHomes(route.Homes)
		route.EgressFloor = normalizePrivateHomeFloor(route.EgressFloor, envelope.EgressMembersOnly)
		if err := fn(recipient, route); err != nil {
			return err
		}
	}
	return iter.Error()
}
