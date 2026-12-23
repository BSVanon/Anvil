package envelope

import (
	"errors"
	"fmt"
	"log/slog"
	"sort"

	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/util"
)

var (
	prefixGossipPublic            = []byte("e2:")
	prefixGossipNoHeartbeat       = []byte("e3:")
	prefixGossipPublicNoHeartbeat = []byte("e4:")
	durableOriginReady            = []byte("m:envelope-origin-v1")
)

const (
	envelopeOriginMigration = "envelope-origin-records"
	originMigrationBatch    = 500
)

func (s *Store) addOriginIndexPuts(batch *leveldb.Batch, primary []byte, env *Envelope, origin Origin) {
	if env == nil || env.Private {
		return
	}
	public := normalizeOrigin(origin).Floor == EgressPublicOK
	for _, prefix := range topicPrefixes(env.Topic) {
		cursor := CursorFor(env)
		if public {
			batch.Put(indexEntryKey(prefixGossipPublic, prefix, cursor), primary)
		}
		if env.Topic == "mesh:heartbeat" {
			continue
		}
		batch.Put(indexEntryKey(prefixGossipNoHeartbeat, prefix, cursor), primary)
		if public {
			batch.Put(indexEntryKey(prefixGossipPublicNoHeartbeat, prefix, cursor), primary)
		}
	}
}

func (s *Store) addOriginIndexDeletes(batch *leveldb.Batch, env *Envelope) {
	if env == nil || env.Private {
		return
	}
	for _, prefix := range topicPrefixes(env.Topic) {
		cursor := CursorFor(env)
		batch.Delete(indexEntryKey(prefixGossipPublic, prefix, cursor))
		batch.Delete(indexEntryKey(prefixGossipNoHeartbeat, prefix, cursor))
		batch.Delete(indexEntryKey(prefixGossipPublicNoHeartbeat, prefix, cursor))
	}
}

func (s *Store) clearOriginIndexes() error {
	batch := new(leveldb.Batch)
	pending := 0
	for _, prefix := range [][]byte{prefixGossipPublic, prefixGossipNoHeartbeat, prefixGossipPublicNoHeartbeat} {
		iter := s.db.NewIterator(util.BytesPrefix(prefix), nil)
		for iter.Next() {
			batch.Delete(append([]byte(nil), iter.Key()...))
			pending++
			if pending == originMigrationBatch {
				if err := s.db.Write(batch, nil); err != nil {
					iter.Release()
					return err
				}
				batch.Reset()
				pending = 0
			}
		}
		err := iter.Error()
		iter.Release()
		if err != nil {
			return err
		}
	}
	if pending > 0 {
		return s.db.Write(batch, nil)
	}
	return nil
}

func (s *Store) deleteOrphanOriginRecords() error {
	return s.deleteOrphansOf(prefixOrigin)
}

// deleteOrphansOf drops every record under prefix (a key family whose keys end
// in a primary key) whose envelope is gone.
func (s *Store) deleteOrphansOf(prefix []byte) error {
	batch := new(leveldb.Batch)
	pending := 0
	iter := s.db.NewIterator(util.BytesPrefix(prefix), nil)
	for iter.Next() {
		key := append([]byte(nil), iter.Key()...)
		primary := key[len(prefix):]
		exists, err := s.db.Has(primary, nil)
		if err != nil {
			iter.Release()
			return err
		}
		if exists {
			continue
		}
		batch.Delete(key)
		pending++
		if pending == originMigrationBatch {
			if err := s.db.Write(batch, nil); err != nil {
				iter.Release()
				return err
			}
			batch.Reset()
			pending = 0
		}
	}
	err := iter.Error()
	iter.Release()
	if err != nil {
		return err
	}
	if pending > 0 {
		return s.db.Write(batch, nil)
	}
	return nil
}

// initializeDurableOrigins both migrates old envelopes fail-closed and
// reconciles the derived egress indexes after a possible rollback through a
// release that did not know about origin side records.
func (s *Store) initializeDurableOrigins(migrationStarted func(string) error, batchWritten func(int) error) error {
	_, markerErr := s.db.Get(durableOriginReady, nil)
	build := errors.Is(markerErr, leveldb.ErrNotFound)
	if markerErr != nil && !build {
		return markerErr
	}
	if err := s.clearOriginIndexes(); err != nil {
		return err
	}
	if err := s.deleteOrphanOriginRecords(); err != nil {
		return err
	}
	// A release that predates the marks deletes an envelope without its mark.
	if err := s.deleteOrphansOf(prefixCountMark); err != nil {
		return err
	}

	batch := new(leveldb.Batch)
	pending := 0
	processed, skipped := 0, 0
	recorded := false
	publicCounts := make(map[string]int)
	iter := s.db.NewIterator(util.BytesPrefix(prefixDurable), nil)
	for iter.Next() {
		stored := append([]byte(nil), iter.Value()...)
		env, err := UnmarshalEnvelope(stored)
		if err != nil {
			skipped++
			continue
		}
		if build && !recorded && migrationStarted != nil {
			if err := migrationStarted(envelopeOriginMigration); err != nil {
				iter.Release()
				return err
			}
			recorded = true
		}
		primary := append([]byte(nil), iter.Key()...)
		origin, found, valid, err := readOriginRecord(s.db, primary, stored)
		if err != nil {
			iter.Release()
			return err
		}
		if found && !valid {
			skipped++
		}
		if !valid {
			origin = MemberOrigin()
			batch.Put(originSideKey(primary), encodeOriginRecord(origin, stored))
		}
		s.addOriginIndexPuts(batch, primary, env, origin)
		if !env.Private && normalizeOrigin(origin).Floor == EgressPublicOK {
			publicCounts[env.Topic]++
		}
		pending++
		if pending == originMigrationBatch {
			if err := s.db.Write(batch, nil); err != nil {
				iter.Release()
				return err
			}
			batch.Reset()
			processed += pending
			pending = 0
			if batchWritten != nil {
				if err := batchWritten(processed); err != nil {
					iter.Release()
					return err
				}
			}
		}
	}
	err := iter.Error()
	iter.Release()
	if err != nil {
		return err
	}
	if pending > 0 {
		if err := s.db.Write(batch, nil); err != nil {
			return err
		}
	}
	if build {
		if err := s.db.Put(durableOriginReady, []byte{1}, nil); err != nil {
			return err
		}
	}
	if skipped > 0 {
		slog.Warn("envelope origin initialization skipped unreadable records", "skipped_records", skipped)
	}
	s.publicMu.Lock()
	s.gossipDurableCounts = publicCounts
	s.publicMu.Unlock()
	return nil
}

func readOriginRecord(db *leveldb.DB, primary, stored []byte) (Origin, bool, bool, error) {
	record, err := db.Get(originSideKey(primary), nil)
	if errors.Is(err, leveldb.ErrNotFound) {
		return MemberOrigin(), false, false, nil
	}
	if err != nil {
		return MemberOrigin(), false, false, err
	}
	origin, valid := decodeOriginRecord(record, stored)
	return origin, true, valid, nil
}

// QueryGossipTopicPrefix returns a bounded mesh catch-up page selected from
// an index that already excludes forbidden origin floors and/or heartbeats.
func (s *Store) QueryGossipTopicPrefix(topic string, limit int, after PageCursor, allowMembersOnly, includeHeartbeat bool) ([]*Envelope, error) {
	return s.queryGossipTopicPrefix(topic, limit, after, allowMembersOnly, includeHeartbeat, false)
}

func (s *Store) queryGossipTopicPrefix(topic string, limit int, after PageCursor, allowMembersOnly, includeHeartbeat, checked bool) ([]*Envelope, error) {
	kind := prefixPublicPull
	publicOriginOnly := false
	if !allowMembersOnly {
		kind = prefixGossipPublic
		publicOriginOnly = true
	}
	if !includeHeartbeat {
		kind = prefixGossipNoHeartbeat
		if !allowMembersOnly {
			kind = prefixGossipPublicNoHeartbeat
		}
	}
	durable, err := s.queryDurableGossipIndex(kind, topic, limit, after, publicOriginOnly, checked)
	if err != nil {
		return nil, err
	}
	s.mu.RLock()
	ephemeral := s.ephemeralPublicByPrefix[topic]
	if !allowMembersOnly {
		ephemeral = s.ephemeralGossipPublic[topic]
	}
	if !includeHeartbeat {
		ephemeral = s.ephemeralNoHeartbeat[topic]
		if !allowMembersOnly {
			ephemeral = s.ephemeralPublicNoHB[topic]
		}
	}
	ephemeral = selectGossipEnvelopes(ephemeral, limit, after)
	s.mu.RUnlock()
	return mergeEnvelopePages(durable, ephemeral, limit), nil
}

func selectGossipEnvelopes(list []*Envelope, limit int, after PageCursor) []*Envelope {
	results := make([]*Envelope, 0, max(limit, 0))
	start := 0
	if after.ID != "" {
		start = sort.Search(len(list), func(i int) bool {
			env := list[i]
			return env.Timestamp < after.Timestamp || env.Timestamp == after.Timestamp && envelopeOrderID(env) > after.ID
		})
	}
	workLimit := 0
	if limit > 0 {
		workLimit = limit + 32
	}
	work := 0
	for _, env := range list[start:] {
		work++
		if workLimit > 0 && work > workLimit {
			break
		}
		if env.IsExpired() {
			continue
		}
		results = append(results, env)
		if limit > 0 && len(results) == limit {
			break
		}
	}
	return results
}

func (s *Store) queryDurableGossipIndex(kind []byte, topic string, limit int, after PageCursor, publicOriginOnly, checked bool) ([]*Envelope, error) {
	rng := util.BytesPrefix(indexTopicPrefix(kind, topic))
	if after.ID != "" {
		rng.Start = append(indexEntryKey(kind, topic, after), 0)
	}
	iter := s.db.NewIterator(rng, nil)
	defer iter.Release()
	results := make([]*Envelope, 0, max(limit, 0))
	workLimit := 0
	if limit > 0 {
		workLimit = limit + 32
	}
	work := 0
	for iter.Next() {
		work++
		if workLimit > 0 && work > workLimit {
			break
		}
		primary := append([]byte(nil), iter.Value()...)
		if checked {
			stored, public, err := s.checkedGossipRow(primary, publicOriginOnly)
			if err != nil {
				return nil, err
			}
			if stored == nil || !public {
				continue
			}
			if env, err := UnmarshalEnvelope(stored); err == nil {
				results = append(results, env)
				if limit > 0 && len(results) == limit {
					break
				}
			}
			continue
		}
		stored, err := s.db.Get(primary, nil)
		if err != nil {
			continue
		}
		if publicOriginOnly && s.durableOrigin(primary, stored).Floor != EgressPublicOK {
			continue
		}
		env, err := UnmarshalEnvelope(stored)
		if err != nil {
			continue
		}
		results = append(results, env)
		if limit > 0 && len(results) == limit {
			break
		}
	}
	if err := iter.Error(); err != nil {
		return nil, fmt.Errorf("iterate gossip envelope index: %w", err)
	}
	return results, nil
}
