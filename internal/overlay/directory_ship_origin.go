package overlay

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"time"

	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/BSVanon/Anvil/pkg/brc"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/util"
)

// This prefix deliberately does not share the v3.8.0 "ship:" range. Older
// binaries therefore never count, decode, prune, or return provenance rows.
var prefixSHIPOrigin = []byte("so2:")

const shipOriginRecordVersion = 1

type shipOriginRecord struct {
	Version uint8                `json:"version"`
	Domain  string               `json:"domain"`
	Floor   envelope.EgressFloor `json:"floor"`
}

func shipOriginKey(primary []byte) []byte {
	return append(append([]byte{}, prefixSHIPOrigin...), primary...)
}

func normalizeSHIPFloor(floor envelope.EgressFloor) envelope.EgressFloor {
	if floor == envelope.EgressPublicOK {
		return floor
	}
	return envelope.EgressMembersOnly
}

func encodeSHIPOrigin(domain string, floor envelope.EgressFloor) ([]byte, error) {
	return json.Marshal(shipOriginRecord{
		Version: shipOriginRecordVersion,
		Domain:  domain,
		Floor:   normalizeSHIPFloor(floor),
	})
}

func decodeSHIPOrigin(record []byte, domain string) (envelope.EgressFloor, bool) {
	var decoded shipOriginRecord
	if json.Unmarshal(record, &decoded) != nil || decoded.Version != shipOriginRecordVersion || decoded.Domain != domain {
		return envelope.EgressMembersOnly, false
	}
	return normalizeSHIPFloor(decoded.Floor), true
}

func (d *Directory) shipFloorLocked(primary []byte, domain string) envelope.EgressFloor {
	record, err := d.db.Get(shipOriginKey(primary), nil)
	if err != nil {
		return envelope.EgressMembersOnly
	}
	floor, ok := decodeSHIPOrigin(record, domain)
	if !ok {
		return envelope.EgressMembersOnly
	}
	return floor
}

// AddSHIPPeer stores a public local/chain-discovered entry and its side record
// atomically. The gossip path below supplies its actual ingress floor.
func (d *Directory) AddSHIPPeer(entry *PeerEntry, script []byte) error {
	if _, err := brc.ValidateSHIPToken(script); err != nil {
		return fmt.Errorf("invalid SHIP token: %w", err)
	}
	entry.LastSeen = time.Now()
	return d.putSHIP(entry, envelope.EgressPublicOK)
}

// AddSHIPPeerFromGossip preserves the interface used by older callers. An
// origin-less mesh write is protected; Manager uses the origin-aware method.
func (d *Directory) AddSHIPPeerFromGossip(identity, domain, nodeName, version, topic string) error {
	return d.AddSHIPPeerFromGossipOrigin(identity, domain, nodeName, version, topic, envelope.MemberOrigin())
}

func (d *Directory) AddSHIPPeerFromGossipOrigin(identity, domain, nodeName, version, topic string, origin envelope.Origin) error {
	now := time.Now()
	return d.putSHIP(&PeerEntry{
		IdentityPub: identity, Domain: domain, NodeName: nodeName, Version: version,
		Topic: topic, TxID: "gossip", DiscoveredAt: now, LastSeen: now,
	}, origin.Floor)
}

func (d *Directory) putSHIP(entry *PeerEntry, proposed envelope.EgressFloor) error {
	data, err := json.Marshal(entry)
	if err != nil {
		return err
	}
	primary := shipKey(entry.Topic, entry.IdentityPub)
	d.mu.Lock()
	defer d.mu.Unlock()
	floor := normalizeSHIPFloor(proposed)
	writeSide := true
	if current, getErr := d.db.Get(primary, nil); getErr == nil {
		var old PeerEntry
		if json.Unmarshal(current, &old) == nil && old.Domain == entry.Domain {
			if side, sideErr := d.db.Get(shipOriginKey(primary), nil); sideErr == nil {
				if currentFloor, valid := decodeSHIPOrigin(side, entry.Domain); valid {
					if currentFloor == envelope.EgressPublicOK || floor != envelope.EgressPublicOK {
						floor = currentFloor
						writeSide = false
					}
				}
			}
		}
	}
	batch := new(leveldb.Batch)
	d.deleteStaleDomainLocked(batch, entry.Topic, entry.Domain, entry.IdentityPub)
	batch.Put(primary, data)
	if writeSide {
		side, encodeErr := encodeSHIPOrigin(entry.Domain, floor)
		if encodeErr != nil {
			return encodeErr
		}
		batch.Put(shipOriginKey(primary), side)
	}
	if err := d.db.Write(batch, nil); err != nil {
		return err
	}
	if writeSide && d.shipOriginWriteHook != nil {
		d.shipOriginWriteHook()
	}
	return nil
}

// ForEachSHIPWithOrigin exposes local metadata without changing PeerEntry or a
// mesh DTO. Missing, malformed, and stale-domain records fail closed.
func (d *Directory) ForEachSHIPWithOrigin(fn func(identity, domain, nodeName, version, topic string, floor envelope.EgressFloor) bool) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	iter := d.db.NewIterator(util.BytesPrefix(prefixSHIP), nil)
	defer iter.Release()
	for iter.Next() {
		var entry PeerEntry
		if json.Unmarshal(iter.Value(), &entry) != nil {
			continue
		}
		primary := append([]byte{}, iter.Key()...)
		if !fn(entry.IdentityPub, entry.Domain, entry.NodeName, entry.Version, entry.Topic, d.shipFloorLocked(primary, entry.Domain)) {
			break
		}
	}
}

// SHIPFloor returns the fail-closed floor for one exact entry/domain pair.
func (d *Directory) SHIPFloor(identity, domain, topic string) envelope.EgressFloor {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.shipFloorLocked(shipKey(topic, identity), domain)
}

func (d *Directory) RemoveSHIPPeer(topic, identityPub string) error {
	primary := shipKey(topic, identityPub)
	d.mu.Lock()
	defer d.mu.Unlock()
	batch := new(leveldb.Batch)
	deleteSHIPBatch(batch, primary)
	return d.db.Write(batch, nil)
}

func (d *Directory) SweepExpired() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	cutoff := time.Now().Add(-d.ttl)
	batch, removed := new(leveldb.Batch), 0
	iter := d.db.NewIterator(util.BytesPrefix(prefixSHIP), nil)
	defer iter.Release()
	for iter.Next() {
		var entry PeerEntry
		if json.Unmarshal(iter.Value(), &entry) != nil {
			continue
		}
		seen := entry.LastSeen
		if seen.IsZero() {
			seen = entry.DiscoveredAt
		}
		if seen.Before(cutoff) {
			deleteSHIPBatch(batch, append([]byte{}, iter.Key()...))
			removed++
		}
	}
	if removed == 0 || d.db.Write(batch, nil) != nil {
		return 0
	}
	return removed
}

func (d *Directory) CleanupOnBoot(localDomains map[string]string, logger *slog.Logger) int {
	d.mu.Lock()
	defer d.mu.Unlock()
	cutoff := time.Now().Add(-d.ttl)
	batch, removed := new(leveldb.Batch), 0
	iter := d.db.NewIterator(util.BytesPrefix(prefixSHIP), nil)
	defer iter.Release()
	for iter.Next() {
		var entry PeerEntry
		if json.Unmarshal(iter.Value(), &entry) != nil {
			continue
		}
		seen := entry.LastSeen
		if seen.IsZero() {
			seen = entry.DiscoveredAt
		}
		expired := seen.Before(cutoff)
		currentID, local := localDomains[entry.Domain]
		staleLocal := local && entry.IdentityPub != currentID
		if !expired && !staleLocal {
			continue
		}
		if logger != nil && expired {
			logger.Info("overlay cleanup: expired entry", "domain", entry.Domain, "identity", truncID(entry.IdentityPub), "last_seen", seen.Format(time.RFC3339))
		}
		if logger != nil && staleLocal {
			logger.Info("overlay cleanup: stale re-key entry", "domain", entry.Domain, "old_identity", truncID(entry.IdentityPub), "current_identity", truncID(currentID))
		}
		deleteSHIPBatch(batch, append([]byte{}, iter.Key()...))
		removed++
	}
	if removed == 0 || d.db.Write(batch, nil) != nil {
		return 0
	}
	return removed
}

func (d *Directory) deleteStaleDomainLocked(batch *leveldb.Batch, topic, domain, currentIdentity string) {
	prefix := append(append([]byte{}, prefixSHIP...), []byte(topic+":")...)
	iter := d.db.NewIterator(util.BytesPrefix(prefix), nil)
	defer iter.Release()
	for iter.Next() {
		var entry PeerEntry
		if json.Unmarshal(iter.Value(), &entry) == nil && entry.Domain == domain && entry.IdentityPub != currentIdentity {
			deleteSHIPBatch(batch, append([]byte{}, iter.Key()...))
		}
	}
}

func (d *Directory) RemoveSHIPPeerByIdentity(identity string) {
	identity = normalizeDirectoryIdentity(identity)
	d.mu.Lock()
	defer d.mu.Unlock()
	batch, removed := new(leveldb.Batch), false
	iter := d.db.NewIterator(util.BytesPrefix(prefixSHIP), nil)
	defer iter.Release()
	for iter.Next() {
		var entry PeerEntry
		if json.Unmarshal(iter.Value(), &entry) == nil && normalizeDirectoryIdentity(entry.IdentityPub) == identity {
			deleteSHIPBatch(batch, append([]byte{}, iter.Key()...))
			removed = true
		}
	}
	if removed {
		_ = d.db.Write(batch, nil)
	}
}

func deleteSHIPBatch(batch *leveldb.Batch, primary []byte) {
	batch.Delete(primary)
	batch.Delete(shipOriginKey(primary))
}
