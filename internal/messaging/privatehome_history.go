package messaging

import (
	"encoding/json"

	"github.com/syndtr/goleveldb/leveldb"
)

const (
	privateHomeRouteVersionLimit = 4
	privateHomeRouteHomeLimit    = 3 * privateHomeRouteVersionLimit
)

func (s *PrivateHomeStore) boundedPrivateHomeRouteLocked(record PrivateHomeRecord, prior PrivateHomeRoute) (PrivateHomeRoute, error) {
	protected, err := s.protectedAcknowledgementHomesLocked(record.Member)
	if err != nil {
		return PrivateHomeRoute{}, err
	}
	history := normalizedPrivateHomeHistory(prior)
	history = append(history, PrivateHomeRouteVersion{
		IssuedAt: record.IssuedAt,
		Homes:    normalizedAckHomes(record.Homes),
	})
	protectedHistory := privateHomeSetDifference(protected, record.Homes)
	for len(history) > privateHomeRouteVersionLimit {
		drop := oldestUnprotectedRouteVersion(history, protectedHistory)
		history = append(history[:drop], history[drop+1:]...)
	}
	route := PrivateHomeRoute{
		EgressFloor: mergePrivateHomeFloor(prior.EgressFloor, record.EgressFloor),
		History:     history,
	}
	addHomes := func(homes []string) {
		for _, home := range normalizedAckHomes(homes) {
			if len(route.Homes) >= privateHomeRouteHomeLimit {
				return
			}
			if !containsPrivateHome(route.Homes, home) {
				route.Homes = append(route.Homes, home)
			}
		}
	}
	// The live set is always routable. A protected acknowledgement gets the
	// next priority; its sidecar remains authoritative even if many later
	// versions force older unprotected homes out of this bounded union.
	addHomes(record.Homes)
	addHomes(protected)
	for i := len(history) - 1; i >= 0; i-- {
		addHomes(history[i].Homes)
	}
	return route, nil
}

func (s *PrivateHomeStore) protectedAcknowledgementHomesLocked(member string) ([]string, error) {
	raw, err := s.messages.db.Get(ackHomesKey(member, ""), nil)
	if err == leveldb.ErrNotFound {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var route AcknowledgementRoute
	if err := json.Unmarshal(raw, &route); err != nil {
		return nil, err
	}
	return normalizedAckHomes(route.Homes), nil
}

func normalizedPrivateHomeHistory(route PrivateHomeRoute) []PrivateHomeRouteVersion {
	if len(route.History) > 0 {
		history := make([]PrivateHomeRouteVersion, 0, len(route.History))
		for _, version := range route.History {
			homes := normalizedAckHomes(version.Homes)
			if len(homes) > 0 {
				history = append(history, PrivateHomeRouteVersion{IssuedAt: version.IssuedAt, Homes: homes})
			}
		}
		return history
	}
	// A legacy route stored only a flat union. Chunk it so the first update
	// migrates it into the same bounded representation.
	homes := normalizedAckHomes(route.Homes)
	history := make([]PrivateHomeRouteVersion, 0, (len(homes)+2)/3)
	for len(homes) > 0 {
		take := min(3, len(homes))
		history = append(history, PrivateHomeRouteVersion{Homes: append([]string(nil), homes[:take]...)})
		homes = homes[take:]
	}
	return history
}

func oldestUnprotectedRouteVersion(history []PrivateHomeRouteVersion, protected []string) int {
	for i := 0; i < len(history)-1; i++ {
		if !homeSetsIntersect(history[i].Homes, protected) {
			return i
		}
	}
	return 0
}

func homeSetsIntersect(first, second []string) bool {
	for _, home := range first {
		if containsPrivateHome(second, home) {
			return true
		}
	}
	return false
}

func privateHomeSetDifference(first, second []string) []string {
	var difference []string
	for _, home := range first {
		if !containsPrivateHome(second, home) {
			difference = append(difference, home)
		}
	}
	return difference
}
