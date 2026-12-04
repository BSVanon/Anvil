package capbox

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/BSVanon/Anvil/internal/store"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/util"
)

// Key layout. Every key is under "cb/". Owner keys are 66 hex characters and
// box IDs 32, so no prefix is ambiguous.
//
//	cb/v                schema version
//	cb/b/<id>           box record (JSON)
//	cb/o/<owner>/<id>   owner index (empty value)
//	cb/sb/<id>          operator box suspension (unix seconds)
//	cb/so/<owner>       operator owner suspension (unix seconds)
const (
	schemaVersion   = "1"
	keyVersion      = "cb/v"
	prefixBox       = "cb/b/"
	prefixOwner     = "cb/o/"
	prefixSuspendID = "cb/sb/"
	prefixSuspendOw = "cb/so/"
	ownerStripes    = 64
)

func boxKey(id string) []byte             { return []byte(prefixBox + id) }
func ownerKey(owner, id string) []byte    { return []byte(prefixOwner + owner + "/" + id) }
func ownerPrefix(owner string) []byte     { return []byte(prefixOwner + owner + "/") }
func suspendBoxKey(id string) []byte      { return []byte(prefixSuspendID + id) }
func suspendOwnerKey(owner string) []byte { return []byte(prefixSuspendOw + owner) }

// Store is the capability box store, one LevelDB in the node's data dir.
type Store struct {
	db              *leveldb.DB
	opts            Options
	bindingKeyPath  string
	bindingKeyMu    sync.Mutex
	stripes         [ownerStripes]sync.Mutex
	limiter         *rateLimiter
	pools           poolState
	tolls           tollState
	tollSweepMu     sync.Mutex
	tollSweepLast   time.Time
	tollSweepCursor []byte
	sink            atomic.Pointer[sinkHolder]
	arrival         atomic.Pointer[func(queueID, owner string)] // see SetArrivalHook
	feeds           atomic.Pointer[feedState]                   // nil until SetFeeds (feed.go)
	testAuthWork    func(authorizationWork)
	// testAfterFeedDeleteMark, when set, runs after a feed delete's first
	// batch; an error stops the delete there (feed_delete.go).
	testAfterFeedDeleteMark func() error
}

// Open opens (or creates) the store at path.
func Open(path string, opts Options) (*Store, error) {
	db, err := store.OpenWithRecover(path, nil)
	if err != nil {
		return nil, fmt.Errorf("open capbox store: %w", err)
	}
	s := &Store{db: db, opts: opts.normalized(), bindingKeyPath: path + bindingKeyFileSuffix}
	s.limiter = newRateLimiter(s.opts.Now)
	s.initPools()
	s.initTolls()
	if err := s.checkVersion(); err != nil {
		_ = db.Close()
		return nil, err
	}
	if err := s.sweepTollQuotes(true); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("sweep toll quotes: %w", err)
	}
	return s, nil
}

// Close closes the store.
func (s *Store) Close() error { return s.db.Close() }

// Options returns the effective node-wide options.
func (s *Store) Options() Options { return s.opts }

func (s *Store) checkVersion() error {
	raw, err := s.db.Get([]byte(keyVersion), nil)
	if errors.Is(err, leveldb.ErrNotFound) {
		return s.db.Put([]byte(keyVersion), []byte(schemaVersion), nil)
	}
	if err != nil {
		return fmt.Errorf("read capbox schema: %w", err)
	}
	if string(raw) != schemaVersion {
		return fmt.Errorf("capbox store schema %q is newer than this release understands", raw)
	}
	return nil
}

// ownerLock serializes management and sends for one owner (striped, so the
// lock set is bounded).
func (s *Store) ownerLock(owner string) *sync.Mutex {
	h := fnv.New32a()
	_, _ = h.Write([]byte(owner))
	return &s.stripes[h.Sum32()%ownerStripes]
}

func (s *Store) now() int64 { return s.opts.Now().Unix() }

// getRecord reads a box record. ok is false when there is none.
func (s *Store) getRecord(id string) (*record, bool, error) {
	if err := s.sweepTollQuotes(false); err != nil {
		return nil, false, err
	}
	raw, err := s.db.Get(boxKey(id), nil)
	if errors.Is(err, leveldb.ErrNotFound) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	var rec record
	if err := json.Unmarshal(raw, &rec); err != nil {
		return nil, false, fmt.Errorf("decode capbox record: %w", err)
	}
	return &rec, true, nil
}

func (s *Store) putRecord(rec *record) error {
	batch := new(leveldb.Batch)
	if err := putRecordBatch(batch, rec); err != nil {
		return err
	}
	return s.db.Write(batch, nil)
}

func putRecordBatch(batch *leveldb.Batch, rec *record) error {
	raw, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	batch.Put(boxKey(rec.ID), raw)
	batch.Put(ownerKey(rec.Owner, rec.ID), nil)
	return nil
}

func (s *Store) retireRecord(rec *record) error {
	batch := new(leveldb.Batch)
	if err := putRecordBatch(batch, rec); err != nil {
		return err
	}
	if err := s.deleteTollQuotePrefix(batch, rec.ID); err != nil {
		return err
	}
	return s.db.Write(batch, nil)
}

func (s *Store) deleteRecord(rec *record) error {
	batch := new(leveldb.Batch)
	batch.Delete(boxKey(rec.ID))
	batch.Delete(ownerKey(rec.Owner, rec.ID))
	batch.Delete(suspendBoxKey(rec.ID))
	if err := s.deleteTollQuotePrefix(batch, rec.ID); err != nil {
		return err
	}
	return s.db.Write(batch, nil)
}

// has reports whether key exists. A read error counts as present, so a
// damaged suspension key keeps refusing rather than failing open.
func (s *Store) has(key []byte) bool {
	ok, err := s.db.Has(key, nil)
	return ok || err != nil
}

// ownerRecords returns every record the owner holds, in ID order.
func (s *Store) ownerRecords(owner string) ([]*record, error) {
	iter := s.db.NewIterator(util.BytesPrefix(ownerPrefix(owner)), nil)
	defer iter.Release()
	var out []*record
	for iter.Next() {
		id := strings.TrimPrefix(string(iter.Key()), string(ownerPrefix(owner)))
		rec, ok, err := s.getRecord(id)
		if err != nil {
			return nil, err
		}
		if ok {
			out = append(out, rec)
		}
	}
	return out, iter.Error()
}

// validID reports whether id has the shape of a box ID.
func validID(id string) bool {
	if len(id) != 2*IDBytes {
		return false
	}
	_, err := hex.DecodeString(id)
	return err == nil && strings.ToLower(id) == id
}

// validOwner reports whether owner is a compressed public key in lowercase
// hex. The store does not parse the curve point; the API's BRC-31 layer
// already authenticated it, and the operator routes check it.
func validOwner(owner string) bool {
	if len(owner) != 66 || (owner[:2] != "02" && owner[:2] != "03") {
		return false
	}
	_, err := hex.DecodeString(owner)
	return err == nil && strings.ToLower(owner) == owner
}

func formatUnix(v int64) []byte { return []byte(strconv.FormatInt(v, 10)) }
