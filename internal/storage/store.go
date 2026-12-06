// Package storage is the node's file storage host: files an uploader pays to
// keep for a retention period, held content-addressed on the node's disk and
// served by random object IDs. Nothing here crosses the mesh.
//
// Layout under <data_dir>/storage:
//
//	objects/<sha256 hex>   content files, written atomically and synced
//	meta/                  LevelDB: object records and indexes
//
// Metadata keys are all under "st/". Object IDs are base58 (no "/"), hashes
// 64 hex characters and uploaders 66, so no prefix is ambiguous.
//
//	st/v                         schema version
//	st/o/<objectID>              object record (JSON)
//	st/h/<hash>/<objectID>       content index (empty value)
//	st/u/<uploader>/<objectID>   uploader index (empty value)
package storage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/BSVanon/Anvil/internal/store"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/opt"
	"github.com/syndtr/goleveldb/leveldb/util"
)

const (
	schemaVersion  = "1"
	keyVersion     = "st/v"
	prefixObject   = "st/o/"
	prefixHash     = "st/h/"
	prefixUploader = "st/u/"

	objectsDirName = "objects"
	metaDirName    = "meta"
)

func objectKey(id string) []byte          { return []byte(prefixObject + id) }
func hashKey(hash, id string) []byte      { return []byte(prefixHash + hash + "/" + id) }
func hashPrefix(hash string) []byte       { return []byte(prefixHash + hash + "/") }
func uploaderKey(owner, id string) []byte { return []byte(prefixUploader + owner + "/" + id) }
func uploaderPrefix(owner string) []byte  { return []byte(prefixUploader + owner + "/") }

// Object is one stored upload. Several objects may share one content file
// when they hold the same bytes.
type Object struct {
	ID                    string `json:"id"`
	Hash                  string `json:"hash"` // SHA-256 of the content, lowercase hex
	Size                  int64  `json:"size"`
	MimeType              string `json:"mime_type"`
	Expiry                int64  `json:"expiry"` // unix seconds
	Uploader              string `json:"uploader"`
	Created               int64  `json:"created"` // unix seconds
	AdvertOutpoint        string `json:"advert_outpoint,omitempty"`
	AdvertBEEF            []byte `json:"advert_beef,omitempty"`
	PendingAdvertOutpoint string `json:"pending_advert_outpoint,omitempty"`
	PendingAdvertBEEF     []byte `json:"pending_advert_beef,omitempty"`
	PendingAdvertExpiry   int64  `json:"pending_advert_expiry,omitempty"`
	// PendingRenewalPrevExpiry is the expiry the pending advert replaces when
	// it is a renewal; 0 for an initial advert.
	PendingRenewalPrevExpiry int64 `json:"pending_renewal_prev_expiry,omitempty"`
	// PendingRenewalUploader is who asked for the renewal in flight: the
	// uploader's BRC-31 identity, or "" for the operator. It is written before
	// the wallet acts, so a renewal whose answer was lost still names its
	// requester when the retry pass adopts the signed successor.
	PendingRenewalUploader string `json:"pending_renewal_uploader,omitempty"`
	// UnansweredRenewalExpiry and UnansweredRenewalPrevExpiry record a
	// renewal the retry pass admitted that no /renew answer has carried yet
	// (their difference is the term it extended). UnansweredRenewalUploader
	// is who asked for it and UnansweredRenewalSetAt when it was admitted:
	// only that uploader's retry of the same term, within a day, answers it
	// without a wallet action (renewal_marker.go).
	UnansweredRenewalExpiry     int64                `json:"unanswered_renewal_expiry,omitempty"`
	UnansweredRenewalPrevExpiry int64                `json:"unanswered_renewal_prev_expiry,omitempty"`
	UnansweredRenewalUploader   string               `json:"unanswered_renewal_uploader,omitempty"`
	UnansweredRenewalSetAt      int64                `json:"unanswered_renewal_set_at,omitempty"`
	Takedown                    bool                 `json:"takedown,omitempty"`
	TakedownSpent               []string             `json:"takedown_spent,omitempty"`
	TakedownRevocations         []TakedownRevocation `json:"takedown_revocations,omitempty"`
	// TakedownOpenActions are revocation actions the wallet holds that have
	// no recorded BEEF yet, kept by reference as soon as CreateAction returns.
	TakedownOpenActions []TakedownOpenAction `json:"takedown_open_actions,omitempty"`
}

// Expired reports whether the object's retention ended before now.
func (o Object) Expired(now time.Time) bool { return now.Unix() > o.Expiry }

// Store is the storage host: the content files, their metadata and the
// space accounting.
type Store struct {
	opts Options
	db   *leveldb.DB

	mu           sync.Mutex
	used         int64          // bytes of distinct content files
	reserved     int64          // bytes held by open reservations
	objects      int            // object records
	refs         map[string]int // content hash -> object records holding it
	reservations map[string]*reservation
	advertising  map[string]bool
	blocked      map[string]struct{}
	blocklistErr error
	advertiser   *Advertiser
	advertWake   chan struct{}
	ctx          context.Context
	cancel       context.CancelFunc
	gcDone       chan struct{}
	advertDone   chan struct{}
	closeOnce    sync.Once
	closeErr     error
}

// Open opens (or creates) the store in opts.Dir.
func Open(opts Options) (*Store, error) {
	opts = opts.normalized()
	if opts.Dir == "" {
		return nil, errors.New("storage directory is not set")
	}
	if err := os.MkdirAll(filepath.Join(opts.Dir, objectsDirName), 0o750); err != nil {
		return nil, fmt.Errorf("create storage directory: %w", err)
	}
	db, err := store.OpenWithRecover(filepath.Join(opts.Dir, metaDirName), nil)
	if err != nil {
		return nil, fmt.Errorf("open storage metadata: %w", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &Store{
		opts: opts, db: db, refs: make(map[string]int), reservations: make(map[string]*reservation),
		advertising: make(map[string]bool), blocked: make(map[string]struct{}),
		advertWake: make(chan struct{}, 1), ctx: ctx, cancel: cancel,
	}
	if err := s.checkVersion(); err != nil {
		_ = db.Close()
		return nil, err
	}
	s.blocklistErr = s.loadBlocklist()
	if err := s.loadAccounting(); err != nil {
		_ = db.Close()
		return nil, err
	}
	if _, err := s.ExpireObjects(); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("expire stored content: %w", err)
	}
	if err := s.cleanObjects(); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("clean storage objects: %w", err)
	}
	s.gcDone, s.advertDone = make(chan struct{}), make(chan struct{})
	go s.runGC()
	go s.runAdvertRetry()
	return s, nil
}

// Close closes the metadata database.
func (s *Store) Close() error {
	s.closeOnce.Do(func() {
		s.cancel()
		<-s.gcDone
		<-s.advertDone
		s.closeErr = s.db.Close()
	})
	return s.closeErr
}

// Options returns the effective options.
func (s *Store) Options() Options { return s.opts }

func (s *Store) checkVersion() error {
	raw, err := s.db.Get([]byte(keyVersion), nil)
	if errors.Is(err, leveldb.ErrNotFound) {
		return s.db.Put([]byte(keyVersion), []byte(schemaVersion), nil)
	}
	if err != nil {
		return fmt.Errorf("read storage schema: %w", err)
	}
	if string(raw) != schemaVersion {
		return fmt.Errorf("storage schema %q is newer than this release understands", raw)
	}
	return nil
}

// loadAccounting rebuilds the in-memory counts from the records at open.
func (s *Store) loadAccounting() error {
	iter := s.db.NewIterator(util.BytesPrefix([]byte(prefixObject)), nil)
	defer iter.Release()
	for iter.Next() {
		var obj Object
		if err := json.Unmarshal(iter.Value(), &obj); err != nil {
			return fmt.Errorf("decode storage record: %w", err)
		}
		if s.refs[obj.Hash] == 0 {
			s.used += obj.Size
		}
		s.refs[obj.Hash]++
		s.objects++
	}
	return iter.Error()
}

func (s *Store) objectPath(hash string) string {
	return filepath.Join(s.opts.Dir, objectsDirName, hash)
}

// Get returns the object with the given ID. ok is false when there is none.
func (s *Store) Get(id string) (Object, bool, error) {
	if !validObjectID(id) {
		return Object{}, false, nil
	}
	raw, err := s.db.Get(objectKey(id), nil)
	if errors.Is(err, leveldb.ErrNotFound) {
		return Object{}, false, nil
	}
	if err != nil {
		return Object{}, false, err
	}
	var obj Object
	if err := json.Unmarshal(raw, &obj); err != nil {
		return Object{}, false, fmt.Errorf("decode storage record: %w", err)
	}
	if obj.Takedown {
		return Object{}, false, nil
	}
	return obj, true, nil
}

// OpenContent opens the content of a live object for reading. ok is false when the
// object is unknown, expired, or its content file is missing.
func (s *Store) OpenContent(id string) (*os.File, Object, bool, error) {
	obj, ok, err := s.Get(id)
	if err != nil || !ok {
		return nil, Object{}, false, err
	}
	if obj.Expired(s.opts.Now()) {
		if err := s.Delete(obj.ID); err != nil {
			return nil, Object{}, false, err
		}
		return nil, Object{}, false, nil
	}
	file, err := os.Open(s.objectPath(obj.Hash))
	if errors.Is(err, os.ErrNotExist) {
		return nil, Object{}, false, nil
	}
	if err != nil {
		return nil, Object{}, false, err
	}
	return file, obj, true, nil
}

// FindByHash returns the live object holding the content hash with the
// farthest expiry, among those the uploader made (any uploader when
// uploader is empty). ok is false when there is none.
func (s *Store) FindByHash(hash, uploader string) (Object, bool, error) {
	iter := s.db.NewIterator(util.BytesPrefix(hashPrefix(hash)), nil)
	defer iter.Release()
	now := s.opts.Now()
	var best Object
	found := false
	for iter.Next() {
		id := strings.TrimPrefix(string(iter.Key()), string(hashPrefix(hash)))
		obj, ok, err := s.Get(id)
		if err != nil {
			return Object{}, false, err
		}
		if !ok || obj.Expired(now) || (uploader != "" && obj.Uploader != uploader) {
			continue
		}
		if !found || obj.Expiry > best.Expiry {
			best, found = obj, true
		}
	}
	return best, found, iter.Error()
}

// List returns up to limit objects in ID order: the uploader's own, or every
// object when uploader is empty. Expired objects are included only when
// withExpired is set. truncated reports that more objects matched.
func (s *Store) List(uploader string, withExpired bool, limit int) (out []Object, truncated bool, err error) {
	now := s.opts.Now()
	if uploader == "" {
		iter := s.db.NewIterator(util.BytesPrefix([]byte(prefixObject)), nil)
		defer iter.Release()
		for iter.Next() {
			var obj Object
			if err := json.Unmarshal(iter.Value(), &obj); err != nil {
				return nil, false, fmt.Errorf("decode storage record: %w", err)
			}
			if obj.Takedown {
				continue
			}
			if !withExpired && obj.Expired(now) {
				continue
			}
			if len(out) == limit {
				return out, true, nil
			}
			out = append(out, obj)
		}
		return out, false, iter.Error()
	}
	iter := s.db.NewIterator(util.BytesPrefix(uploaderPrefix(uploader)), nil)
	defer iter.Release()
	for iter.Next() {
		id := strings.TrimPrefix(string(iter.Key()), string(uploaderPrefix(uploader)))
		obj, ok, err := s.Get(id)
		if err != nil {
			return nil, false, err
		}
		if !ok || (!withExpired && obj.Expired(now)) {
			continue
		}
		if len(out) == limit {
			return out, true, nil
		}
		out = append(out, obj)
	}
	return out, false, iter.Error()
}

// putRecord writes an object record and its indexes in one batch.
func (s *Store) putRecord(obj Object) error {
	raw, err := json.Marshal(obj)
	if err != nil {
		return err
	}
	batch := new(leveldb.Batch)
	batch.Put(objectKey(obj.ID), raw)
	batch.Put(hashKey(obj.Hash, obj.ID), nil)
	batch.Put(uploaderKey(obj.Uploader, obj.ID), nil)
	return s.db.Write(batch, &opt.WriteOptions{Sync: true})
}
