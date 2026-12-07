package capbox

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"

	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/util"
)

const (
	prefixHomeDelete = "cb/hr/"
)

type homeDeleteRecord struct {
	Owner             string           `json:"owner"`
	ID                string           `json:"id"`
	Kind              string           `json:"kind"`
	Version           uint64           `json:"version"`
	CreatedAt         int64            `json:"createdAt,omitempty"` // the deleted box's creation time
	HomeFloor         *homeEgressFloor `json:"homeFloor,omitempty"`
	PendingHomes      []string         `json:"pendingHomes,omitempty"`
	AcknowledgedHomes []string         `json:"acknowledgedHomes,omitempty"`
}

func homeDeleteToken(id string) string {
	digest := sha256.Sum256([]byte(id))
	return hex.EncodeToString(digest[:])
}

func homeDeleteKey(owner, id string) []byte {
	return []byte(prefixHomeDelete + owner + "/" + homeDeleteToken(id))
}

func homeSecrets(entries []secretEntry) []HomeSecret {
	out := make([]HomeSecret, len(entries))
	for i, entry := range entries {
		out[i] = HomeSecret{Hash: entry.Hash, ValidUntil: entry.ValidUntil}
	}
	return out
}

func storedHomeSecrets(entries []HomeSecret) ([]secretEntry, bool) {
	if len(entries) > maxSecretsPerBox {
		return nil, false
	}
	out := make([]secretEntry, len(entries))
	for i, entry := range entries {
		decoded, err := hex.DecodeString(entry.Hash)
		if err != nil || len(decoded) != 32 || lowerHex(entry.Hash) != entry.Hash || entry.ValidUntil < 0 {
			return nil, false
		}
		out[i] = secretEntry{Hash: entry.Hash, ValidUntil: entry.ValidUntil}
	}
	return out, true
}

func (s *Store) homeSetup(rec *record) (HomeSetupCopy, error) {
	copy := HomeSetupCopy{
		ID: rec.ID, Kind: rec.Kind, Owner: rec.Owner, Version: rec.HomeVersion,
		Mode: rec.Mode, MessageBox: rec.MessageBox, CreatedAt: rec.CreatedAt,
		ExpiresAt: rec.ExpiresAt, RevokedAt: rec.RevokedAt, SecretHashes: homeSecrets(rec.Secrets),
		RatePerMinute: rec.RatePerMinute, MaxMessages: rec.MaxMessages,
		MaxBytes: rec.MaxBytes, SecureFirstUse: rec.SecureFirstUse,
		EgressFloor: storedHomeFloor(rec.HomeFloor),
	}
	if rec.Kind != KindFeed || rec.Feed == nil {
		return copy, nil
	}
	copy.Feed = &HomeFeedSetup{
		MaxAgeSeconds: rec.Feed.MaxAgeSeconds, MaxPosts: rec.Feed.MaxPosts, MaxBytes: rec.Feed.MaxBytes,
	}
	iter := s.db.NewIterator(util.BytesPrefix([]byte(prefixFeedMember+rec.ID+"/")), nil)
	defer iter.Release()
	for iter.Next() {
		var stored member
		if json.Unmarshal(iter.Value(), &stored) != nil {
			continue
		}
		copy.Members = append(copy.Members, HomeMemberSetup{
			ID: stored.ID, CreatedAt: stored.CreatedAt, Secrets: homeSecrets(stored.Secrets),
		})
	}
	return copy, iter.Error()
}

func (s *Store) emitHomeSetup(rec *record) {
	copy, err := s.homeSetup(rec)
	if err == nil {
		s.emitHome(HomeEvent{Owner: rec.Owner, Setup: &copy})
	}
}

func (s *Store) emitHomeDelete(owner, id, kind string, version uint64, createdAt int64, floor homeEgressFloor) {
	if hook := s.homeHook.Load(); hook == nil || *hook == nil {
		// No backup homes are wired in: the marker has no co-home to wait for.
		_ = s.SetHomeSetupDeleteHomes(owner, id, nil, nil)
		return
	}
	copy := HomeSetupCopy{Owner: owner, ID: id, Kind: kind, Version: version, Deleted: true, CreatedAt: createdAt,
		EgressFloor: floor}
	s.emitHome(HomeEvent{Owner: owner, Setup: &copy})
}

// ForEachHomeSetup streams current setup snapshots and durable delete markers
// for one owner. Plaintext secrets and suspension keys are never included.
func (s *Store) ForEachHomeSetup(owner string, fn func(HomeSetupCopy) error) error {
	if !validOwner(owner) || fn == nil {
		return ErrInvalidOwner
	}
	records, err := s.ownerRecords(owner)
	if err != nil {
		return err
	}
	for _, rec := range records {
		if rec.Kind != KindQueue && rec.Kind != KindFeed {
			continue
		}
		copy, err := s.homeSetup(rec)
		if err != nil {
			return err
		}
		if err := fn(copy); err != nil {
			return err
		}
	}
	prefix := []byte(prefixHomeDelete + owner + "/")
	iter := s.db.NewIterator(util.BytesPrefix(prefix), nil)
	defer iter.Release()
	for iter.Next() {
		var deleted homeDeleteRecord
		if json.Unmarshal(iter.Value(), &deleted) != nil || deleted.Owner != owner {
			continue
		}
		if err := fn(HomeSetupCopy{Owner: owner, ID: deleted.ID, Kind: deleted.Kind, Version: deleted.Version,
			Deleted: true, EgressFloor: storedHomeFloor(deleted.HomeFloor)}); err != nil {
			return err
		}
	}
	return iter.Error()
}

func (s *Store) homeDelete(owner, id string) (homeDeleteRecord, bool, error) {
	raw, err := s.db.Get(homeDeleteKey(owner, id), nil)
	if errors.Is(err, leveldb.ErrNotFound) {
		return homeDeleteRecord{}, false, nil
	}
	if err != nil {
		return homeDeleteRecord{}, false, err
	}
	var deleted homeDeleteRecord
	if json.Unmarshal(raw, &deleted) != nil {
		return homeDeleteRecord{}, false, ErrInvalidOption
	}
	return deleted, true, nil
}

func putHomeDelete(batch *leveldb.Batch, deleted homeDeleteRecord) error {
	raw, err := json.Marshal(deleted)
	if err != nil {
		return err
	}
	batch.Put(homeDeleteKey(deleted.Owner, deleted.ID), raw)
	return nil
}

func clearHomeDelete(batch *leveldb.Batch, owner, id string) {
	batch.Delete(homeDeleteKey(owner, id))
}

// applyHomeSetup applies a newer setup snapshot. The gossip layer authenticates
// the current named-home route before calling; this method enforces local caps.
// floor receives the stored provenance floor that governs the box after the
// merge with what this home already held, whether or not the copy applied.
func (s *Store) applyHomeSetup(copy HomeSetupCopy, floor *envelope.EgressFloor) (bool, error) {
	if !validOwner(copy.Owner) || !validID(copy.ID) || copy.Version == 0 ||
		(copy.Kind != KindQueue && copy.Kind != KindFeed) || !validStoredHomeFloor(copy.EgressFloor) {
		return false, ErrInvalidOption
	}
	lock := s.ownerLock(copy.Owner)
	lock.Lock()
	defer lock.Unlock()
	existing, exists, err := s.getRecord(copy.ID)
	if err != nil {
		return false, err
	}
	deleted, hadDelete, err := s.homeDelete(copy.Owner, copy.ID)
	if err != nil {
		return false, err
	}
	if retired, retiredErr := s.retiredHomeDeleteVersion(copy.Owner, copy.ID); retiredErr != nil {
		return false, retiredErr
	} else if retired >= copy.Version {
		return false, nil
	}
	if !exists && !hadDelete {
		if below, err := s.belowRetiredHorizon(copy); err != nil {
			return false, err
		} else if below {
			return false, errHomeCopyRefused
		}
	}
	version := uint64(0)
	if exists {
		if existing.Owner != copy.Owner || existing.Kind != copy.Kind {
			return false, ErrInvalidOption
		}
		version = existing.HomeVersion
	}
	copy.EgressFloor, err = s.mergeExistingSetupFloor(existing, exists, deleted, hadDelete, copy.EgressFloor)
	if err != nil {
		return false, err
	}
	*floor = copy.EgressFloor
	if hadDelete && deleted.Version > version {
		version = deleted.Version
	}
	if copy.Version < version {
		return false, nil
	}
	if copy.Version == version {
		// A delete wins an equal-version race. Two live mutations converge on
		// the lexicographically larger canonical snapshot.
		if hadDelete && deleted.Version == version {
			return false, nil
		}
		if !exists {
			return false, nil
		}
		if !copy.Deleted {
			local, err := s.homeSetup(existing)
			if err != nil || !homeSetupTieWins(copy, local) {
				return false, err
			}
		}
	}
	if copy.Deleted {
		return s.applyHomeSetupDelete(copy, existing, exists)
	}
	if copy.Kind == KindQueue {
		return s.applyHomeQueueSetup(copy, existing, exists)
	}
	return s.applyHomeFeedSetup(copy, existing, exists)
}

func (s *Store) applyHomeSetupDelete(copy HomeSetupCopy, existing *record, exists bool) (bool, error) {
	batch := new(leveldb.Batch)
	if exists {
		batch.Delete(boxKey(copy.ID))
		batch.Delete(ownerKey(copy.Owner, copy.ID))
		batch.Delete(suspendBoxKey(copy.ID))
	}
	deleted := homeDeleteRecord{Owner: copy.Owner, ID: copy.ID, Kind: copy.Kind, Version: copy.Version,
		CreatedAt: copy.CreatedAt, HomeFloor: homeFloorPointer(copy.EgressFloor)}
	if deleted.CreatedAt == 0 && exists {
		deleted.CreatedAt = existing.CreatedAt
	}
	if err := putHomeDelete(batch, deleted); err != nil {
		return false, err
	}
	if existing != nil && existing.Kind == KindFeed && existing.Feed != nil {
		fs := s.feeds.Load()
		if fs == nil {
			return false, ErrFeedsDisabled
		}
		if err := s.commitFeedBatch(fs, batch, -existing.Feed.Bytes, false); err != nil {
			return false, err
		}
		for _, prefix := range []string{
			prefixFeedMember + copy.ID + "/", prefixFeedIndex + copy.ID + "/", prefixFeedPost + copy.ID + "/", prefixHomePostDelete + copy.ID + "/",
		} {
			if err := s.purgePrefix([]byte(prefix)); err != nil {
				return false, err
			}
		}
		fs.hub.notify(copy.ID)
		return true, nil
	}
	return true, s.db.Write(batch, nil)
}

func (s *Store) applyHomeQueueSetup(copy HomeSetupCopy, existing *record, exists bool) (bool, error) {
	secrets, ok := storedHomeSecrets(copy.SecretHashes)
	if !ok || !validMessageBox(copy.MessageBox) ||
		(copy.Mode != ModeCapability && copy.Mode != ModePaid) ||
		copy.RatePerMinute < 1 || copy.RatePerMinute > s.opts.BoxRatePerMinute ||
		copy.MaxMessages < 1 || copy.MaxMessages > s.opts.BoxMaxMessages ||
		copy.MaxBytes < 1 || copy.MaxBytes > s.opts.BoxMaxBytes ||
		(copy.SecureFirstUse && copy.Mode == ModePaid) {
		return false, ErrInvalidOption
	}
	if !exists {
		held, err := s.purgeOwner(copy.Owner, s.now())
		if err != nil {
			return false, err
		}
		pending, err := s.countPendingHomeDeletes(copy.Owner, KindQueue)
		if err != nil {
			return false, err
		}
		if countKind(held, KindQueue)+pending >= s.opts.MaxBoxesPerOwner {
			return false, ErrBoxLimit
		}
	}
	rec := &record{
		ID: copy.ID, Kind: KindQueue, Owner: copy.Owner, HomeVersion: copy.Version,
		HomeFloor: homeFloorPointer(copy.EgressFloor),
		Mode:      copy.Mode, MessageBox: copy.MessageBox, CreatedAt: copy.CreatedAt,
		ExpiresAt: copy.ExpiresAt, RevokedAt: copy.RevokedAt, Secrets: secrets,
		RatePerMinute: copy.RatePerMinute, MaxMessages: copy.MaxMessages,
		MaxBytes: copy.MaxBytes, SecureFirstUse: copy.SecureFirstUse,
	}
	if exists {
		rec.BoundKeyHash = existing.BoundKeyHash
	}
	raw, err := json.Marshal(rec)
	if err != nil {
		return false, err
	}
	batch := new(leveldb.Batch)
	batch.Put(boxKey(rec.ID), raw)
	batch.Put(ownerKey(rec.Owner, rec.ID), nil)
	clearHomeDelete(batch, rec.Owner, rec.ID)
	return true, s.db.Write(batch, nil)
}

func (s *Store) applyHomeFeedSetup(copy HomeSetupCopy, existing *record, exists bool) (bool, error) {
	fs := s.feeds.Load()
	if fs == nil {
		return false, ErrFeedsDisabled
	}
	if copy.Feed == nil || copy.Feed.MaxAgeSeconds < 1 || copy.Feed.MaxPosts < 1 || copy.Feed.MaxBytes < 1 ||
		len(copy.Members) > fs.opts.MaxMembersPerFeed {
		return false, ErrInvalidOption
	}
	if !exists {
		held, err := s.ownerRecords(copy.Owner)
		if err != nil {
			return false, err
		}
		pending, err := s.countPendingHomeDeletes(copy.Owner, KindFeed)
		if err != nil {
			return false, err
		}
		if countKind(held, KindFeed)+pending >= fs.opts.MaxFeedsPerOwner {
			return false, ErrFeedLimit
		}
	}
	meta := &feedMeta{MaxAgeSeconds: copy.Feed.MaxAgeSeconds, MaxPosts: copy.Feed.MaxPosts, MaxBytes: copy.Feed.MaxBytes}
	if exists && existing.Feed != nil {
		meta.LastSeq, meta.Posts, meta.Bytes = existing.Feed.LastSeq, existing.Feed.Posts, existing.Feed.Bytes
	}
	rec := &record{ID: copy.ID, Kind: KindFeed, Owner: copy.Owner, HomeVersion: copy.Version,
		HomeFloor: homeFloorPointer(copy.EgressFloor), CreatedAt: copy.CreatedAt, Feed: meta}
	recRaw, err := json.Marshal(rec)
	if err != nil {
		return false, err
	}
	batch := new(leveldb.Batch)
	for _, prefix := range []string{prefixFeedMember + copy.ID + "/", prefixFeedIndex + copy.ID + "/"} {
		iter := s.db.NewIterator(util.BytesPrefix([]byte(prefix)), nil)
		for iter.Next() {
			batch.Delete(append([]byte(nil), iter.Key()...))
		}
		if err := iter.Error(); err != nil {
			iter.Release()
			return false, err
		}
		iter.Release()
	}
	for _, copied := range copy.Members {
		secrets, ok := storedHomeSecrets(copied.Secrets)
		if !validMemberID(copied.ID) || !ok || len(secrets) == 0 {
			return false, ErrInvalidOption
		}
		stored := member{ID: copied.ID, CreatedAt: copied.CreatedAt, Secrets: secrets}
		raw, err := json.Marshal(stored)
		if err != nil {
			return false, err
		}
		batch.Put(memberKey(copy.ID, copied.ID), raw)
		for _, secret := range secrets {
			batch.Put(indexKey(copy.ID, secret.Hash), []byte(copied.ID))
		}
	}
	batch.Put(boxKey(rec.ID), recRaw)
	batch.Put(ownerKey(rec.Owner, rec.ID), nil)
	clearHomeDelete(batch, rec.Owner, rec.ID)
	return true, s.db.Write(batch, nil)
}
