package overlay

import (
	"encoding/json"
	"errors"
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

// SHIPPublicationOrigin distinguishes a retained ingress decision from a
// v3.8.0-shaped record that predates origin tracking. Wire egress continues to
// use SHIPFloor, whose missing-origin behavior remains fail closed.
type SHIPPublicationOrigin struct {
	Floor    envelope.EgressFloor
	Retained bool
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
	return d.shipPublicationOriginLocked(primary, domain).Floor
}

func (d *Directory) shipPublicationOriginLocked(primary []byte, domain string) SHIPPublicationOrigin {
	record, err := d.db.Get(shipOriginKey(primary), nil)
	if err != nil {
		return SHIPPublicationOrigin{
			Floor: envelope.EgressMembersOnly, Retained: !errors.Is(err, leveldb.ErrNotFound),
		}
	}
	floor, ok := decodeSHIPOrigin(record, domain)
	if !ok {
		return SHIPPublicationOrigin{Floor: envelope.EgressMembersOnly, Retained: true}
	}
	return SHIPPublicationOrigin{Floor: floor, Retained: true}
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

// AddSHIPPeerFromGossip preserves the v3.8.0 origin-less storage shape used by
// older callers. Manager uses the origin-aware method.
func (d *Directory) AddSHIPPeerFromGossip(identity, domain, nodeName, version, topic string) error {
	now := time.Now()
	return d.putSHIPLegacy(&PeerEntry{
		IdentityPub: identity, Domain: domain, NodeName: nodeName, Version: version,
		Topic: topic, TxID: gossipTxID, DiscoveredAt: now, LastSeen: now,
	})
}

func (d *Directory) AddSHIPPeerFromGossipOrigin(identity, domain, nodeName, version, topic string, origin envelope.Origin) error {
	now := time.Now()
	return d.putSHIP(&PeerEntry{
		IdentityPub: identity, Domain: domain, NodeName: nodeName, Version: version,
		Topic: topic, TxID: gossipTxID, DiscoveredAt: now, LastSeen: now,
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
	if d.refusesSelfDomainLocked(entry) {
		return ErrSelfDomainClaim
	}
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

func (d *Directory) putSHIPLegacy(entry *PeerEntry) error {
	data, err := json.Marshal(entry)
	if err != nil {
		return err
	}
	primary := shipKey(entry.Topic, entry.IdentityPub)
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.refusesSelfDomainLocked(entry) {
		return ErrSelfDomainClaim
	}
	batch := new(leveldb.Batch)
	d.deleteStaleDomainLocked(batch, entry.Topic, entry.Domain, entry.IdentityPub)
	batch.Put(primary, data)
	return d.db.Write(batch, nil)
}

// ForEachSHIPWithOrigin exposes local metadata without changing PeerEntry or a
// mesh DTO. Missing, malformed, and stale-domain records fail closed.
func (d *Directory) ForEachSHIPWithOrigin(fn func(identity, domain, nodeName, version, topic string, floor envelope.EgressFloor) bool) {
	d.ForEachSHIPWithPublicationOrigin(func(identity, domain, nodeName, version, topic string, origin SHIPPublicationOrigin) bool {
		return fn(identity, domain, nodeName, version, topic, origin.Floor)
	})
}

// ForEachSHIPWithPublicationOrigin retains the missing-origin distinction
// needed for open-node upgrade compatibility on public HTTP reads.
func (d *Directory) ForEachSHIPWithPublicationOrigin(fn func(identity, domain, nodeName, version, topic string, origin SHIPPublicationOrigin) bool) {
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
		if !fn(entry.IdentityPub, entry.Domain, entry.NodeName, entry.Version, entry.Topic, d.shipPublicationOriginLocked(primary, entry.Domain)) {
			break
		}
	}
}

// LookupSHIPByTopicWithPublicationOrigin returns each entry for a topic with
// the publication origin read under the same lock. A concurrent refresh can't
// pair an older entry with a newer floor.
func (d *Directory) LookupSHIPByTopicWithPublicationOrigin(topic string) ([]*PeerEntry, []SHIPPublicationOrigin, error) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	prefix := append(append([]byte{}, prefixSHIP...), []byte(topic+":")...)
	iter := d.db.NewIterator(util.BytesPrefix(prefix), nil)
	defer iter.Release()
	var entries []*PeerEntry
	var origins []SHIPPublicationOrigin
	for iter.Next() {
		var entry PeerEntry
		if json.Unmarshal(iter.Value(), &entry) != nil {
			continue
		}
		entries = append(entries, &entry)
		if d.shipLookupHook != nil {
			d.shipLookupHook()
		}
		origins = append(origins, d.shipPublicationOriginLocked(append([]byte{}, iter.Key()...), entry.Domain))
	}
	return entries, origins, iter.Error()
}

// SHIPFloor returns the fail-closed floor for one exact entry/domain pair.
func (d *Directory) SHIPFloor(identity, domain, topic string) envelope.EgressFloor {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.shipFloorLocked(shipKey(topic, identity), domain)
}

// SHIPPublicationOrigin reports both the public-read floor and whether it was
// retained. Missing provenance is not silently converted into a public floor.
func (d *Directory) SHIPPublicationOrigin(identity, domain, topic string) SHIPPublicationOrigin {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.shipPublicationOriginLocked(shipKey(topic, identity), domain)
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
		if entry.TxID == selfRegisteredTxID {
			continue // lives as long as the configuration names it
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

// CleanupOnBoot removes expired entries, entries of this node's own domains
// under a different identity, and this node's own entries the configuration no
// longer names: a self-registered entry on a domain not in localDomains or on a
// topic not in topics.
func (d *Directory) CleanupOnBoot(localDomains map[string]string, topics []string, logger *slog.Logger) int {
	d.mu.Lock()
	defer d.mu.Unlock()
	configured := make(map[string]struct{}, len(topics))
	for _, topic := range topics {
		configured[topic] = struct{}{}
	}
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
		expired := seen.Before(cutoff) && entry.TxID != selfRegisteredTxID
		currentID, local := localDomains[entry.Domain]
		staleLocal := local && entry.IdentityPub != currentID
		if entry.TxID == selfRegisteredTxID {
			if _, named := configured[entry.Topic]; !local || !named {
				staleLocal = true // the configuration no longer names this domain or topic
			}
		}
		if !expired && !staleLocal {
			continue
		}
		if logger != nil && expired {
			logger.Info("overlay cleanup: expired entry", "domain", entry.Domain, "identity", truncID(entry.IdentityPub), "last_seen", seen.Format(time.RFC3339))
		}
		if logger != nil && staleLocal {
			logger.Info("overlay cleanup: stale local entry", "domain", entry.Domain, "old_identity", truncID(entry.IdentityPub), "current_identity", truncID(currentID))
		}
		deleteSHIPBatch(batch, append([]byte{}, iter.Key()...))
		removed++
	}
	if removed == 0 || d.db.Write(batch, nil) != nil {
		return 0
	}
	return removed
}

// deleteStaleDomainLocked drops other identities on the same domain and
// topic. A self-registered entry is never removed here: only the boot cleanup
// retires it, when this node's own identity changes.
func (d *Directory) deleteStaleDomainLocked(batch *leveldb.Batch, topic, domain, currentIdentity string) {
	d.eachDomainEntryLocked(topic, domain, func(key []byte, entry PeerEntry) {
		if entry.IdentityPub != currentIdentity && entry.TxID != selfRegisteredTxID {
			deleteSHIPBatch(batch, key)
		}
	})
}

func (d *Directory) eachDomainEntryLocked(topic, domain string, fn func(key []byte, entry PeerEntry)) {
	prefix := append(append([]byte{}, prefixSHIP...), []byte(topic+":")...)
	iter := d.db.NewIterator(util.BytesPrefix(prefix), nil)
	defer iter.Release()
	for iter.Next() {
		var entry PeerEntry
		if json.Unmarshal(iter.Value(), &entry) == nil && entry.Domain == domain {
			fn(append([]byte{}, iter.Key()...), entry)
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
