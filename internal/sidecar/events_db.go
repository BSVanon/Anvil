package sidecar

import (
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math"
	"time"

	"github.com/BSVanon/Anvil/internal/store"
	"github.com/syndtr/goleveldb/leveldb"
	lerrors "github.com/syndtr/goleveldb/leveldb/errors"
	"github.com/syndtr/goleveldb/leveldb/opt"
	"github.com/syndtr/goleveldb/leveldb/storage"
	"github.com/syndtr/goleveldb/leveldb/util"
)

// Sort the high-water mark beyond the eight-byte event key range.
var nextEventKey = append(eventKey(math.MaxUint64), 0)
var eventSync = &opt.WriteOptions{Sync: true}

type eventDB struct {
	*leveldb.DB
	next, oldest uint64
	lastTime     int64
	epoch        string // random id of this journal, stored inside it
}

type encodedEvent struct {
	sub  *eventSubscription
	data json.RawMessage
}

// epochKey sorts after every event key and the high-water marker, so range
// scans over events never see it.
var epochKey = append(append([]byte{}, nextEventKey...), "epoch"...)

func eventKey(seq uint64) []byte {
	return binary.BigEndian.AppendUint64(nil, seq)
}

// errJournalUnreadable marks a journal whose LevelDB files are corrupt beyond
// recovery or whose stored records do not parse. Only this case moves the
// directory aside. Transient I/O errors and prune write failures are plain
// faults: they retry later and move nothing. The detail is deliberately not
// carried.
var errJournalUnreadable = errors.New("unreadable event journal")

func openEventDB(path string, _ time.Time, _ uint64) (*eventDB, error) {
	db, repaired, err := store.OpenWithRecoveryStatus(path, nil)
	if err != nil {
		if isCorruption(err) {
			err = errJournalUnreadable
		}
		return nil, err
	}
	events := &eventDB{DB: db, next: 1, oldest: 1}
	if err := events.load(repaired); err != nil {
		_ = db.Close()
		if isCorruption(err) {
			err = errJournalUnreadable
		}
		return nil, err
	}
	return events, nil
}

func isCorruption(err error) bool {
	var corrupt *lerrors.ErrCorrupted
	var storageCorrupt *storage.ErrCorrupted
	return errors.Is(err, errJournalUnreadable) || errors.As(err, &corrupt) ||
		errors.As(err, &storageCorrupt) || lerrors.IsCorrupted(err)
}

// loadEpoch rotates the epoch after repair, which may have dropped records.
func (db *eventDB) loadEpoch(repaired bool) error {
	raw, err := db.Get(epochKey, nil)
	if !repaired && err == nil && len(raw) == 16 {
		db.epoch = string(raw)
		return nil
	}
	if err != nil && !errors.Is(err, leveldb.ErrNotFound) {
		return err
	}
	var id [8]byte
	if _, err := rand.Read(id[:]); err != nil {
		return err
	}
	epoch := hex.EncodeToString(id[:])
	if err := db.Put(epochKey, []byte(epoch), eventSync); err != nil {
		return err
	}
	db.epoch = epoch
	return nil
}

func eventNext(db interface {
	Get([]byte, *opt.ReadOptions) ([]byte, error)
}) (uint64, error) {
	raw, err := db.Get(nextEventKey, nil)
	switch {
	case errors.Is(err, leveldb.ErrNotFound):
		return 1, nil
	case err != nil:
		return 0, err
	case len(raw) == 8 && binary.BigEndian.Uint64(raw) >= 2:
		return binary.BigEndian.Uint64(raw), nil
	default:
		return 1, nil
	}
}

// load takes the high-water mark from the stored marker and from the last
// stored event, whichever is higher, so a recovered journal continues its
// sequence instead of restarting below a side-car's cursor.
func (db *eventDB) load(repaired bool) error {
	if err := db.loadEpoch(repaired); err != nil {
		return err
	}
	next, err := eventNext(db)
	if err != nil {
		return err
	}
	it := db.NewIterator(&util.Range{Limit: nextEventKey}, nil)
	first, last := uint64(0), uint64(0)
	if it.First() && len(it.Key()) == 8 {
		first = binary.BigEndian.Uint64(it.Key())
		if it.Last() && len(it.Key()) == 8 {
			last = binary.BigEndian.Uint64(it.Key())
		}
	}
	err = it.Error()
	it.Release()
	if err != nil {
		return err
	}
	if last >= next {
		next = last + 1
		if err := db.Put(nextEventKey, eventKey(next), eventSync); err != nil {
			return err
		}
	}
	db.next, db.oldest = next, next
	if last == 0 {
		return nil
	}
	db.oldest = first
	var event Event
	raw, err := db.Get(eventKey(last), nil)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(raw, &event); err != nil {
		return errJournalUnreadable
	}
	db.lastTime = event.Time
	return nil
}

// append writes the events and the new high-water mark in one synced batch.
func (db *eventDB) append(now time.Time, limit uint64, events []encodedEvent) error {
	if db.next+uint64(len(events)) >= math.MaxUint64 {
		return errors.New("event sequence exhausted")
	}
	next, oldest, lastTime := db.next, db.oldest, db.lastTime
	batch := new(leveldb.Batch)
	for _, p := range events {
		event := Event{Seq: next, Time: max(lastTime, now.Unix()), Family: familyNames[p.sub.family], Data: p.data}
		value, err := json.Marshal(event)
		if err != nil {
			return err
		}
		batch.Put(eventKey(event.Seq), value)
		lastTime = event.Time
		next++
	}
	batch.Put(nextEventKey, eventKey(next))
	for next-oldest > limit {
		batch.Delete(eventKey(oldest))
		oldest++
	}
	if err := db.Write(batch, eventSync); err != nil {
		return err
	}
	db.next, db.oldest, db.lastTime = next, oldest, lastTime
	return nil
}

func (db *eventDB) prune(now time.Time, limit uint64) error {
	cutoff := now.Add(-eventMaxAge).Unix()
	for db.oldest < db.next {
		it := db.NewIterator(nil, nil)
		batch := new(leveldb.Batch)
		oldest := db.oldest
		for ok := it.Seek(eventKey(oldest)); ok && len(it.Key()) == 8 && batch.Len() < 4096; ok = it.Next() {
			seq := binary.BigEndian.Uint64(it.Key())
			if db.next-seq <= limit {
				var event Event
				if err := json.Unmarshal(it.Value(), &event); err != nil {
					it.Release()
					return errJournalUnreadable
				}
				if event.Time > cutoff {
					break
				}
			}
			batch.Delete(it.Key())
			oldest = seq + 1
		}
		err := it.Error()
		it.Release()
		if err != nil || batch.Len() == 0 {
			return err
		}
		if err := db.Write(batch, eventSync); err != nil {
			return err
		}
		db.oldest = oldest
	}
	return nil
}
