package capbox

import (
	"encoding/json"
	"errors"
	"strings"

	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/util"
)

// PoolView is what the owner sees of one pool. It holds no item content.
type PoolView struct {
	ID          string `json:"id"`
	CreatedAt   int64  `json:"created_at"`
	Items       int    `json:"items"`
	HasFallback bool   `json:"has_fallback"`
	Suspended   bool   `json:"suspended"`
}

// PoolDetail is a pool with the IDs of its single-use items.
type PoolDetail struct {
	PoolView
	ItemIDs []string `json:"item_ids"`
}

// CreatePool makes an empty pool for owner.
func (s *Store) CreatePool(owner string) (PoolView, error) {
	if !validOwner(owner) {
		return PoolView{}, ErrInvalidOwner
	}
	lock := s.ownerLock(owner)
	lock.Lock()
	defer lock.Unlock()
	if s.has(suspendOwnerKey(owner)) {
		return PoolView{}, ErrOwnerSuspended
	}
	held, err := s.ownerPoolIDs(owner)
	if err != nil {
		return PoolView{}, err
	}
	if len(held) >= s.opts.PoolsPerOwner {
		return PoolView{}, ErrPoolLimit
	}
	var rec poolRecord
	for {
		id, err := newID()
		if err != nil {
			return PoolView{}, err
		}
		if _, exists, err := s.getPool(id); err != nil {
			return PoolView{}, err
		} else if !exists {
			rec = poolRecord{ID: id, Owner: owner, CreatedAt: s.now()}
			break
		}
	}
	raw, err := json.Marshal(rec)
	if err != nil {
		return PoolView{}, err
	}
	batch := new(leveldb.Batch)
	batch.Put(poolKey(rec.ID), raw)
	batch.Put(poolOwnerKey(owner, rec.ID), nil)
	if err := s.db.Write(batch, nil); err != nil {
		return PoolView{}, err
	}
	return PoolView{ID: rec.ID, CreatedAt: rec.CreatedAt}, nil
}

// PublishItems adds single-use items to a pool, all or none, and returns
// their IDs in order. Items stay opaque unless a live paid queue uses the
// pool for tolls, when the BRC-29 key ID format is checked and an item
// repeating another item or one the pool holds is refused.
func (s *Store) PublishItems(owner, pool string, items [][]byte) ([]string, error) {
	if len(items) == 0 {
		return nil, ErrItemInvalid
	}
	for _, item := range items {
		if err := s.checkItem(item); err != nil {
			return nil, err
		}
	}
	lock := s.ownerLock(owner)
	lock.Lock()
	defer lock.Unlock()
	if s.has(suspendOwnerKey(owner)) {
		return nil, ErrOwnerSuspended
	}
	if _, err := s.ownedPool(owner, pool); err != nil {
		return nil, err
	}
	if s.has(poolSuspendKey(pool)) {
		return nil, ErrPoolNotFound
	}
	usedForToll, err := s.poolUsedForToll(owner, pool)
	if err != nil {
		return nil, err
	}
	if usedForToll {
		if err := s.checkTollPublish(owner, pool, items); err != nil {
			return nil, err
		}
	}
	have, err := s.countItems(pool)
	if err != nil {
		return nil, err
	}
	if have+len(items) > s.opts.PoolMaxItems {
		return nil, ErrPoolFull
	}
	batch := new(leveldb.Batch)
	ids := make([]string, 0, len(items))
	var added int64
	for _, item := range items {
		id, err := newID()
		if err != nil {
			return nil, err
		}
		batch.Put(poolItemKey(pool, id), item)
		ids = append(ids, id)
		added += int64(len(item))
	}
	if err := s.commitPool(batch, owner, added, false); err != nil {
		return nil, err
	}
	return ids, nil
}

func (s *Store) checkItem(item []byte) error {
	if len(item) == 0 {
		return ErrItemInvalid
	}
	if len(item) > s.opts.PoolMaxItemBytes {
		return ErrItemTooLarge
	}
	return nil
}

// ListPools lists the owner's pools with counts.
func (s *Store) ListPools(owner string) ([]PoolView, error) {
	ids, err := s.ownerPoolIDs(owner)
	if err != nil {
		return nil, err
	}
	out := make([]PoolView, 0, len(ids))
	for _, id := range ids {
		view, err := s.poolView(owner, id)
		if err != nil {
			return nil, err
		}
		out = append(out, view)
	}
	return out, nil
}

// PoolItems lists one pool with the IDs of its single-use items.
func (s *Store) PoolItems(owner, pool string) (PoolDetail, error) {
	view, err := s.poolView(owner, pool)
	if err != nil {
		return PoolDetail{}, err
	}
	detail := PoolDetail{PoolView: view, ItemIDs: []string{}}
	iter := s.db.NewIterator(util.BytesPrefix(poolItemPrefix(pool)), nil)
	defer iter.Release()
	for iter.Next() {
		detail.ItemIDs = append(detail.ItemIDs, strings.TrimPrefix(string(iter.Key()), string(poolItemPrefix(pool))))
	}
	return detail, iter.Error()
}

// DeleteItem removes one single-use item.
func (s *Store) DeleteItem(owner, pool, item string) error {
	lock := s.ownerLock(owner)
	lock.Lock()
	defer lock.Unlock()
	if _, err := s.ownedPool(owner, pool); err != nil {
		return err
	}
	if !validID(item) {
		return ErrNotFound
	}
	raw, err := s.db.Get(poolItemKey(pool, item), nil)
	if errors.Is(err, leveldb.ErrNotFound) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	batch := new(leveldb.Batch)
	batch.Delete(poolItemKey(pool, item))
	return s.commitPool(batch, owner, -int64(len(raw)), false)
}

// DeletePool removes a pool with all its items and its fallback.
func (s *Store) DeletePool(owner, pool string) error {
	lock := s.ownerLock(owner)
	lock.Lock()
	defer lock.Unlock()
	if _, err := s.ownedPool(owner, pool); err != nil {
		return err
	}
	batch := new(leveldb.Batch)
	batch.Delete(poolKey(pool))
	batch.Delete(poolOwnerKey(owner, pool))
	batch.Delete(poolFallbackKey(pool))
	batch.Delete(poolSuspendKey(pool))
	var freed int64
	if fallback, err := s.db.Get(poolFallbackKey(pool), nil); err == nil {
		freed += int64(len(fallback))
	} else if !errors.Is(err, leveldb.ErrNotFound) {
		return err
	}
	iter := s.db.NewIterator(util.BytesPrefix(poolItemPrefix(pool)), nil)
	for iter.Next() {
		batch.Delete(append([]byte(nil), iter.Key()...))
		freed += int64(len(iter.Value()))
	}
	iter.Release()
	if err := iter.Error(); err != nil {
		return err
	}
	return s.commitPool(batch, owner, -freed, false)
}

// SetFallback sets the pool's one reusable item, replacing any earlier one. A
// nil item clears it; clearing is allowed to a suspended owner, setting is not.
func (s *Store) SetFallback(owner, pool string, item []byte) error {
	if item != nil {
		if err := s.checkItem(item); err != nil {
			return err
		}
	}
	lock := s.ownerLock(owner)
	lock.Lock()
	defer lock.Unlock()
	if item != nil && s.has(suspendOwnerKey(owner)) {
		return ErrOwnerSuspended
	}
	if _, err := s.ownedPool(owner, pool); err != nil {
		return err
	}
	if item != nil && s.has(poolSuspendKey(pool)) {
		return ErrPoolNotFound
	}
	var old int64
	if prev, err := s.db.Get(poolFallbackKey(pool), nil); err == nil {
		old = int64(len(prev))
	} else if !errors.Is(err, leveldb.ErrNotFound) {
		return err
	}
	batch := new(leveldb.Batch)
	if item == nil {
		batch.Delete(poolFallbackKey(pool))
		return s.commitPool(batch, owner, -old, false)
	}
	batch.Put(poolFallbackKey(pool), item)
	return s.commitPool(batch, owner, int64(len(item))-old, false)
}

func (s *Store) poolView(owner, pool string) (PoolView, error) {
	rec, err := s.ownedPool(owner, pool)
	if err != nil {
		return PoolView{}, err
	}
	items, err := s.countItems(pool)
	if err != nil {
		return PoolView{}, err
	}
	hasFallback, err := s.db.Has(poolFallbackKey(pool), nil)
	if err != nil {
		return PoolView{}, err
	}
	return PoolView{
		ID: rec.ID, CreatedAt: rec.CreatedAt, Items: items, HasFallback: hasFallback,
		Suspended: s.has(suspendOwnerKey(owner)) || s.has(poolSuspendKey(pool)),
	}, nil
}

func (s *Store) ownerPoolIDs(owner string) ([]string, error) {
	iter := s.db.NewIterator(util.BytesPrefix(poolOwnerPrefix(owner)), nil)
	defer iter.Release()
	var ids []string
	for iter.Next() {
		ids = append(ids, strings.TrimPrefix(string(iter.Key()), string(poolOwnerPrefix(owner))))
	}
	return ids, iter.Error()
}

func (s *Store) countItems(pool string) (int, error) {
	iter := s.db.NewIterator(util.BytesPrefix(poolItemPrefix(pool)), nil)
	defer iter.Release()
	n := 0
	for iter.Next() {
		n++
	}
	return n, iter.Error()
}
