package messaging

import (
	"encoding/json"
	"errors"
	"sort"
	"strconv"
	"strings"

	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/util"
)

var prefixAckHomes = []byte("ak:h:")

// AcknowledgementRoute is durable delivery metadata for an acknowledgement
// tombstone. Homes only grows while the tombstone is protected.
type AcknowledgementRoute struct {
	Homes       []string             `json:"homes"`
	EgressFloor envelope.EgressFloor `json:"egressFloor"`
}

// ProtectAcknowledgementEntries binds stored tombstones to every home that
// may hold the acknowledged copy. Wire entries are translated back to their
// local tombstone keys before the sidecar is written.
func (s *Store) ProtectAcknowledgementEntries(recipient string, entries, homes []string, floor envelope.EgressFloor, localIdentity string) error {
	recipient, err := normalizeRecipient(recipient)
	if err != nil {
		return err
	}
	homes = normalizedAckHomes(homes)
	if len(homes) == 0 {
		return nil
	}
	floor = normalizePrivateHomeFloor(floor, envelope.EgressMembersOnly)
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	protected := false
	for _, entry := range entries {
		localEntry, ok := localAckEntry(entry, localIdentity)
		if !ok {
			continue
		}
		primary := ackPrimaryKey(recipient, localEntry)
		if _, err := s.db.Get(primary, nil); err != nil {
			if errors.Is(err, leveldb.ErrNotFound) {
				continue
			}
			return err
		}
		protected = true
	}
	if !protected {
		return nil
	}
	key := ackHomesKey(recipient, "")
	route := AcknowledgementRoute{EgressFloor: floor}
	if raw, err := s.db.Get(key, nil); err == nil {
		_ = json.Unmarshal(raw, &route)
	}
	route.Homes = unionAckHomes(route.Homes, homes)
	route.EgressFloor = mergePrivateHomeFloor(route.EgressFloor, floor)
	raw, err := json.Marshal(route)
	if err != nil {
		return err
	}
	batch := new(leveldb.Batch)
	batch.Put(key, raw)
	return s.db.Write(batch, nil)
}

// ForEachProtectedAcknowledgementPage streams tombstones owed to target,
// independent of the owner's current home record.
func (s *Store) ForEachProtectedAcknowledgementPage(target string, size int, localIdentity string, fn func(string, []string, AcknowledgementRoute) error) error {
	if size < 1 {
		size = 1
	}
	s.expireAckTombstones()
	target = strings.ToLower(target)
	iter := s.db.NewIterator(util.BytesPrefix(prefixAckHomes), nil)
	defer iter.Release()
	var recipient string
	var route AcknowledgementRoute
	flush := func() error {
		if recipient == "" || !containsPrivateHome(route.Homes, target) {
			return nil
		}
		return s.ForEachAcknowledgementPage(recipient, size, localIdentity, func(entries []string) error {
			return fn(recipient, entries, route)
		})
	}
	for iter.Next() {
		nextRecipient, _, ok := splitAckHomesKey(iter.Key())
		if !ok {
			continue
		}
		var nextRoute AcknowledgementRoute
		if json.Unmarshal(iter.Value(), &nextRoute) != nil {
			continue
		}
		if recipient != "" && recipient != nextRecipient {
			if err := flush(); err != nil {
				return err
			}
			route = AcknowledgementRoute{}
		}
		recipient = nextRecipient
		nextRoute.EgressFloor = normalizePrivateHomeFloor(nextRoute.EgressFloor, envelope.EgressMembersOnly)
		route.Homes = unionAckHomes(route.Homes, nextRoute.Homes)
		route.EgressFloor = mergePrivateHomeFloor(route.EgressFloor, nextRoute.EgressFloor)
	}
	if err := iter.Error(); err != nil {
		return err
	}
	return flush()
}

func localAckEntry(entry, localIdentity string) (string, bool) {
	parsed, structured := parseAckEntry(entry)
	if !structured {
		return entry, ValidateClientMessageID(entry) == nil
	}
	if parsed.upTo {
		return parsed.id, true
	}
	if strings.EqualFold(parsed.origin, localIdentity) {
		parsed.origin = "local"
	}
	return formatAckEntry(parsed), true
}

func normalizedAckHomes(homes []string) []string {
	set := make(map[string]struct{}, len(homes))
	for _, home := range homes {
		home = strings.ToLower(home)
		if len(home) == 66 {
			set[home] = struct{}{}
		}
	}
	out := make([]string, 0, len(set))
	for home := range set {
		out = append(out, home)
	}
	sort.Strings(out)
	return out
}

func unionAckHomes(first, second []string) []string {
	return normalizedAckHomes(append(append([]string(nil), first...), second...))
}

func ackHomesKey(recipient, messageID string) []byte {
	key := append(append([]byte(nil), prefixAckHomes...), recipient...)
	return append(key, messageID...)
}

func splitAckHomesKey(key []byte) (string, string, bool) {
	offset := len(prefixAckHomes)
	if len(key) < offset+66 {
		return "", "", false
	}
	return string(key[offset : offset+66]), string(key[offset+66:]), true
}

func formatAckTimestamp(timestamp int64) string {
	return strconv.FormatInt(timestamp, 10)
}
