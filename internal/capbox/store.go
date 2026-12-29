package capbox

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"log"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/BSVanon/Anvil/internal/netguard"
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
	db             *leveldb.DB
	opts           Options
	bindingKeyPath string
	bindingKeyMu   sync.Mutex
	stripes        [ownerStripes]sync.Mutex
	homeDeleteMu   sync.Mutex
	limiter        *rateLimiter
	pools          poolState
	tolls          tollState
	tollSweepMu    sync.Mutex
	tollSweepLast  time.Time
	bindMu         sync.Mutex // orders binding deletes against the used mark (toll_sweep.go)
	sink           atomic.Pointer[sinkHolder]
	arrival        atomic.Pointer[func(queueID, owner string)] // see SetArrivalHook
	homeHook       atomic.Pointer[func(HomeEvent)]
	homeFloor      atomic.Pointer[homeFloorResolver]
	feeds          atomic.Pointer[feedState] // nil until SetFeeds (feed.go)
	postSeqSalt    uint64                    // this home's post-sequence component (feed_posts.go)
	testAuthWork   func(authorizationWork)
	// Test hooks: a failure the toll sweep reports, and a shorter sweep budget.
	testSweepError  func() error
	testCountError  func() error
	testSweepBudget time.Duration
	// testAfterFeedDeleteMark, when set, runs after a feed delete's first
	// batch; an error stops the delete there (feed_delete.go).
	testAfterFeedDeleteMark func() error
	// testFinishDeleteError, when set, fails the purge of one feed's leftovers.
	testFinishDeleteError func(feedID string) error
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
	if s.postSeqSalt, err = newPostSeqSalt(); err != nil {
		_ = db.Close()
		return nil, err
	}
	s.initTolls()
	s.testSweepError = s.opts.testSweepError
	if err := s.checkVersion(); err != nil {
		_ = db.Close()
		return nil, err
	}
	s.testCountError = s.opts.testCountError
	// A count that fails here does not stop the node: it opens refusing new
	// quotes, and the sweep recounts (toll_count.go).
	if err := s.countTollBindings(); err != nil {
		log.Printf("capbox: counting toll bindings failed, new quotes are refused until it succeeds: %v", netguard.ErrorClass(err))
		s.markTollCountUnknown()
	}
	// A failed sweep here only leaves retired bindings for the next pass
	// (send-time checks never depend on it), so the node still opens.
	if err := s.sweepTollQuotes(true); err != nil {
		log.Printf("capbox: startup toll binding sweep failed: %v", netguard.ErrorClass(err))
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
	indexed, err := s.deleteTollQuotePrefix(batch, rec.ID)
	if err != nil {
		return err
	}
	return s.writeBindingDeletes(batch, indexed)
}

func (s *Store) deleteRecord(rec *record) error {
	version := rec.HomeVersion + 1
	if version == 1 {
		version = 2
	}
	batch := new(leveldb.Batch)
	batch.Delete(boxKey(rec.ID))
	batch.Delete(ownerKey(rec.Owner, rec.ID))
	batch.Delete(suspendBoxKey(rec.ID))
	floor := mergeStoredHomeFloor(storedHomeFloor(rec.HomeFloor), s.currentHomeFloor(rec.Owner))
	if err := putHomeDelete(batch, homeDeleteRecord{Owner: rec.Owner, ID: rec.ID, Kind: rec.Kind, Version: version,
		CreatedAt: rec.CreatedAt, HomeFloor: homeFloorPointer(floor)}); err != nil {
		return err
	}
	indexed, err := s.deleteTollQuotePrefix(batch, rec.ID)
	if err != nil {
		return err
	}
	if err := s.writeBindingDeletes(batch, indexed); err != nil {
		return err
	}
	s.emitHomeDelete(rec.Owner, rec.ID, rec.Kind, version, rec.CreatedAt, floor)
	return nil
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
