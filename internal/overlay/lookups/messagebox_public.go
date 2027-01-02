package lookups

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/BSVanon/Anvil/internal/overlay/topics"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/opt"
	"github.com/syndtr/goleveldb/leveldb/util"
)

const (
	mbDerivedPrefix    = "lk_messagebox:pub"
	mbPublicPrefix     = mbDerivedPrefix + ":"
	mbPublicReverse    = mbDerivedPrefix + "o:"
	mbPublicMarker     = mbDerivedPrefix + "lic-index"
	mbTopic            = topics.MessageBoxTopicName
	mbRevisionAttempts = 3
)

var (
	ErrPublicAdvertIndexNotReady     = errors.New("messagebox public index not ready")
	ErrPublicAdvertIndexInconsistent = errors.New("messagebox public index inconsistent")
	errMBRevisionChanged             = errors.New("messagebox topic revision changed")
	errMBMalformedItem               = errors.New("malformed messagebox legacy item")
)

func init() { storage.RegisterDerivedPrefix(mbTopic, mbDerivedPrefix) }

type mbPublicView interface {
	storage.FocusView
	prefixIterator
}

type mbPublicSnapshot interface {
	mbPublicView
	Release()
}

type mbRevisionStore interface {
	CaptureTopicRevision(string) (storage.TopicRevision, error)
	CommitIfRevision(string, storage.TopicRevision, *leveldb.Batch) (bool, error)
	CommitDerivedPage(string, func() (*leveldb.Batch, error)) error
}

type mbPublicIndex struct {
	store    mbRevisionStore
	snapshot func() (mbPublicSnapshot, error)
	write    func(*leveldb.Batch, *opt.WriteOptions) error

	// Serializes derived writes, dirty transitions, and marker publication.
	// Legacy callbacks leave lookupIndexMu before taking this lock.
	mu         sync.Mutex
	stopped    bool
	generation uint64
	pending    map[transaction.Outpoint]struct{}
	fullSweep  bool
	// A nil nonce invalidates even snapshots with the previous marker.
	ready    atomic.Pointer[string]
	failures atomic.Uint64
	wake     chan struct{}
}

func newMBPublicIndex(db *leveldb.DB, store mbRevisionStore) *mbPublicIndex {
	return &mbPublicIndex{
		store: store, snapshot: func() (mbPublicSnapshot, error) { return db.GetSnapshot() },
		write: db.Write, wake: make(chan struct{}, 1), pending: make(map[transaction.Outpoint]struct{}),
	}
}

// PublicAdvertIndexFailures counts auxiliary callback failures and malformed
// live public item rows skipped on committed rebuild pages since startup.
func (s *MessageBoxLookupService) PublicAdvertIndexFailures() uint64 {
	if idx := s.publicIndex.Load(); idx != nil {
		return idx.failures.Load()
	}
	return 0
}

func (s *MessageBoxLookupService) maintainPublicAdmission(txid *chainhash.Hash, vout uint32) {
	if idx := s.publicIndex.Load(); idx != nil {
		idx.maintain(func() error { return idx.admit(&transaction.Outpoint{Txid: *txid, Index: vout}) })
	}
}

func (idx *mbPublicIndex) maintain(update func() error) {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	if idx.stopped {
		return
	}
	if err := update(); err != nil {
		idx.generation++
		idx.invalidate()
	}
}

// invalidate is called with mu held.
func (idx *mbPublicIndex) invalidate() {
	idx.ready.Store(nil)
	idx.failures.Add(1)
	select {
	case idx.wake <- struct{}{}:
	default:
	}
}

func (idx *mbPublicIndex) admit(op *transaction.Outpoint) error {
	ctx := context.Background()
	stage := func(view mbPublicView, batch *leveldb.Batch) error {
		key, host, err := publicAdvertOrigin(view, op)
		if err != nil || key == nil {
			return err
		}
		return stagePublicPair(view, batch, op, key, host)
	}
	err := idx.tryRevision(ctx, stage)
	if !errors.Is(err, errMBRevisionChanged) {
		return err
	}
	if idx.fullSweep {
		// Bound overflow recovery: later refusals repair inline until the
		// post-overflow snapshot has published, so it can't overflow again.
		return idx.commitPublicPage(ctx, stage)
	}
	if _, queued := idx.pending[*op]; !queued {
		if len(idx.pending) < mbPublicPageSize {
			idx.pending[*op] = struct{}{}
		} else {
			idx.fullSweep = true
			idx.generation++ // The next pinned pass includes this omitted outpoint.
		}
	}
	idx.invalidate()
	return nil
}

func (idx *mbPublicIndex) remove(op *transaction.Outpoint, legacyKey []byte) error {
	view, err := idx.snapshot()
	if err != nil {
		return err
	}
	defer view.Release()
	// A newer legacy admission can finish before this auxiliary removal.
	present, err := view.Has(itemKey(mbItemPrefix, &op.Txid, op.Index), nil)
	if err != nil || present {
		return err
	}
	reverse := itemKey(mbPublicReverse, &op.Txid, op.Index)
	var expected []byte
	if legacyKey != nil {
		expected = publicKeyFromLegacy(legacyKey)
	}
	key, err := view.Get(reverse, nil)
	if errors.Is(err, leveldb.ErrNotFound) {
		if expected == nil {
			// Repeat notification. A forward orphan with neither point
			// locator is discoverable only by the forward-prefix sweep.
			return nil
		}
		exists, err := view.Has(expected, nil)
		if err == nil && exists {
			return ErrPublicAdvertIndexInconsistent
		}
		return err
	}
	if err != nil {
		return err
	}
	if !publicKeyFor(key, op) || (expected != nil && !bytes.Equal(key, expected)) {
		return ErrPublicAdvertIndexInconsistent
	}
	exists, err := view.Has(key, nil)
	if err != nil {
		return err
	}
	if !exists {
		return ErrPublicAdvertIndexInconsistent
	}
	batch := new(leveldb.Batch)
	batch.Delete(key)
	batch.Delete(reverse)
	return idx.write(batch, nil)
}

func publicOutpoint(key []byte) (*transaction.Outpoint, bool) {
	prefixEnd := bytes.IndexByte(key[len(mbPublicPrefix):], ':')
	if prefixEnd < 0 {
		return nil, false
	}
	return decodeMBIndexOutpoint(key, len(mbPublicPrefix)+prefixEnd+1)
}

func publicKeyFor(key []byte, op *transaction.Outpoint) bool {
	if !bytes.HasPrefix(key, []byte(mbPublicPrefix)) {
		return false
	}
	got, ok := publicOutpoint(key)
	return ok && *got == *op
}

type publicAdvertValue struct {
	Host string `json:"host"`
}

func publicKeyFromLegacy(key []byte) []byte {
	return append([]byte(mbPublicPrefix), key[len(mbIDPrefix):]...)
}

func publicAdvertOrigin(view storage.FocusView, op *transaction.Outpoint) ([]byte, string, error) {
	protected, err := storage.ReadOutputProtected(view, mbTopic, op)
	if err != nil || protected {
		return nil, "", err
	}
	state, err := storage.ReadOutputState(view, mbTopic, op)
	if err != nil || state != storage.OutputLive {
		return nil, "", err
	}
	body, err := view.Get(itemKey(mbItemPrefix, &op.Txid, op.Index), nil)
	if errors.Is(err, leveldb.ErrNotFound) {
		return nil, "", nil
	}
	if err != nil {
		return nil, "", err
	}
	var rec messageboxRecord
	if err := json.Unmarshal(body, &rec); err != nil || rec.IdentityKey == "" || rec.Host == "" {
		return nil, "", errMBMalformedItem
	}
	key := mbIndexKey(rec.IdentityKey, rec.AdmittedAt, &op.Txid, op.Index)
	return publicKeyFromLegacy(key), rec.Host, nil
}

func stagePublicPair(view storage.FocusView, batch *leveldb.Batch, op *transaction.Outpoint, key []byte, host string) error {
	reverse := itemKey(mbPublicReverse, &op.Txid, op.Index)
	prev, err := view.Get(reverse, nil)
	if err != nil && !errors.Is(err, leveldb.ErrNotFound) {
		return err
	}
	if !bytes.Equal(prev, key) && publicKeyFor(prev, op) {
		batch.Delete(prev)
	}
	if key == nil {
		if err == nil {
			batch.Delete(reverse)
		}
		return nil
	}
	if !bytes.Equal(prev, key) {
		batch.Put(reverse, key)
	}
	value, err := json.Marshal(publicAdvertValue{Host: host})
	if err != nil {
		return err
	}
	stored, err := view.Get(key, nil)
	if err != nil && !errors.Is(err, leveldb.ErrNotFound) {
		return err
	}
	if !bytes.Equal(stored, value) {
		batch.Put(key, value)
	}
	return nil
}

// PublicAdvert identifies one live public host advertisement.
type PublicAdvert struct {
	Host     string
	Outpoint *transaction.Outpoint
}

type PublicAdvertPage struct {
	Adverts   []PublicAdvert
	Truncated bool
}

// PublicAdvertsAt reads the index and engine state from the caller's snapshot.
func (s *MessageBoxLookupService) PublicAdvertsAt(view mbPublicView, identityKey string, maxVisible, maxHidden, maxPrivate int) (PublicAdvertPage, error) {
	idx := s.publicIndex.Load()
	if idx == nil {
		return PublicAdvertPage{}, ErrPublicAdvertIndexNotReady
	}
	nonce := idx.ready.Load()
	if nonce == nil {
		return PublicAdvertPage{}, ErrPublicAdvertIndexNotReady
	}
	marker, err := view.Get([]byte(mbPublicMarker), nil)
	if errors.Is(err, leveldb.ErrNotFound) || (err == nil && string(marker) != *nonce) {
		return PublicAdvertPage{}, ErrPublicAdvertIndexNotReady
	}
	if err != nil {
		return PublicAdvertPage{}, err
	}
	page, err := readPublicAdverts(view, identityKey, maxVisible, maxHidden, maxPrivate)
	if idx.ready.Load() != nonce {
		return PublicAdvertPage{}, ErrPublicAdvertIndexNotReady
	}
	return page, err
}

func readPublicAdverts(view mbPublicView, identityKey string, maxVisible, maxHidden, maxPrivate int) (page PublicAdvertPage, err error) {
	prefix := mbPublicPrefix + strings.ToLower(identityKey) + ":"
	iter := view.NewIterator(util.BytesPrefix([]byte(prefix)), nil)
	defer iter.Release()
	var hidden, private int
	for len(page.Adverts) < maxVisible && iter.Next() {
		op, ok := decodeMBIndexOutpoint(iter.Key(), len(prefix))
		if !ok {
			return PublicAdvertPage{}, ErrPublicAdvertIndexInconsistent
		}
		protected, err := storage.ReadOutputProtected(view, mbTopic, op)
		if err != nil {
			return PublicAdvertPage{}, err
		}
		if protected {
			private++
			if private > maxPrivate {
				return PublicAdvertPage{}, ErrPublicAdvertIndexInconsistent
			}
			continue
		}
		state, err := storage.ReadOutputState(view, mbTopic, op)
		if err != nil {
			return PublicAdvertPage{}, err
		}
		if state != storage.OutputLive {
			hidden++
			if hidden > maxHidden {
				page.Truncated = true
				break
			}
			continue
		}
		var advert publicAdvertValue
		if err := json.Unmarshal(iter.Value(), &advert); err != nil || advert.Host == "" {
			return PublicAdvertPage{}, ErrPublicAdvertIndexInconsistent
		}
		page.Adverts = append(page.Adverts, PublicAdvert{Host: advert.Host, Outpoint: op})
	}
	return page, iter.Error()
}
