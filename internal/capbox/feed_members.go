package capbox

import (
	"encoding/hex"
	"encoding/json"
	"errors"

	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/util"
)

// Feed key layout, all under "cb/" (see store.go).
//
//	cb/fm/<feed>/<member>        member record (JSON)
//	cb/fh/<feed>/<secret hash>   index: member ID, one key per accepted secret
//	cb/fp/<feed>/<seq>           post (JSON); seq is 16 lowercase hex digits
//
// A read secret is looked up by its hash, so a reader costs a fixed number of
// reads however many members the feed has. The hash of a 256-bit random
// secret reveals nothing about the secret, so the lookup needs no
// constant-time compare; the final compare is constant-time anyway.
const (
	prefixFeedMember = "cb/fm/"
	prefixFeedIndex  = "cb/fh/"
	prefixFeedPost   = "cb/fp/"

	dummyMemberID = "0000000000000000"
)

func memberKey(feed, member string) []byte { return []byte(prefixFeedMember + feed + "/" + member) }
func indexKey(feed, hash string) []byte    { return []byte(prefixFeedIndex + feed + "/" + hash) }

// member is one reader's record. The ID is opaque to the node and to every
// reader; only the owner holds the map from it to a person.
type member struct {
	ID        string        `json:"id"`
	CreatedAt int64         `json:"created_at"`
	Secrets   []secretEntry `json:"secrets"`
}

// MemberView is what the owner sees of one member. It holds no secret.
type MemberView struct {
	ID              string `json:"id"`
	CreatedAt       int64  `json:"created_at"`
	PreviousValidTo int64  `json:"previous_secret_valid_until,omitempty"`
}

func (s *Store) memberCount(feed string) int {
	iter := s.db.NewIterator(util.BytesPrefix([]byte(prefixFeedMember+feed+"/")), nil)
	defer iter.Release()
	n := 0
	for iter.Next() {
		n++
	}
	return n
}

func (s *Store) getMember(feed, id string) (*member, error) {
	raw, err := s.db.Get(memberKey(feed, id), nil)
	if errors.Is(err, leveldb.ErrNotFound) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	var m member
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, err
	}
	return &m, nil
}

func validMemberID(id string) bool {
	if len(id) != 2*memberIDBytes {
		return false
	}
	_, err := hex.DecodeString(id)
	return err == nil && id == lowerHex(id)
}

func lowerHex(v string) string {
	out := []byte(v)
	for i, c := range out {
		if c >= 'A' && c <= 'F' {
			out[i] = c + 32
		}
	}
	return string(out)
}

// IssueMember adds a reader to the feed and returns the member ID and the
// read secret. The secret is returned once and never stored.
func (s *Store) IssueMember(owner, feed string) (memberID, secret string, err error) {
	fs := s.feeds.Load()
	if fs == nil {
		return "", "", ErrFeedsDisabled
	}
	lock := s.ownerLock(owner)
	lock.Lock()
	defer lock.Unlock()
	rec, err := s.ownedFeedActive(owner, feed)
	if err != nil {
		return "", "", err
	}
	if s.memberCount(feed) >= fs.opts.MaxMembersPerFeed {
		return "", "", ErrMemberLimit
	}
	for {
		memberID, err = randomHex(memberIDBytes)
		if err != nil {
			return "", "", err
		}
		if _, gerr := s.getMember(feed, memberID); errors.Is(gerr, ErrNotFound) {
			break
		} else if gerr != nil {
			return "", "", gerr
		}
	}
	secret, err = newSecret()
	if err != nil {
		return "", "", err
	}
	m := &member{ID: memberID, CreatedAt: s.now(), Secrets: []secretEntry{{Hash: hashHex(secret)}}}
	raw, err := json.Marshal(m)
	if err != nil {
		return "", "", err
	}
	batch := new(leveldb.Batch)
	batch.Put(memberKey(feed, memberID), raw)
	batch.Put(indexKey(feed, m.Secrets[0].Hash), []byte(memberID))
	rec.HomeVersion++
	recRaw, err := json.Marshal(rec)
	if err != nil {
		return "", "", err
	}
	batch.Put(boxKey(rec.ID), recRaw)
	if err := s.db.Write(batch, nil); err != nil {
		return "", "", err
	}
	s.emitHomeSetup(rec)
	return memberID, secret, nil
}

// RevokeMember removes a reader at once: every secret of the member stops
// working, and a stream on one is closed by its next check.
func (s *Store) RevokeMember(owner, feed, memberID string) error {
	if s.feeds.Load() == nil {
		return ErrFeedsDisabled
	}
	lock := s.ownerLock(owner)
	lock.Lock()
	defer lock.Unlock()
	rec, err := s.ownedFeed(owner, feed)
	if err != nil {
		return err
	}
	if !validMemberID(memberID) {
		return ErrNotFound
	}
	m, err := s.getMember(feed, memberID)
	if err != nil {
		return err
	}
	batch := new(leveldb.Batch)
	batch.Delete(memberKey(feed, memberID))
	for _, entry := range m.Secrets {
		batch.Delete(indexKey(feed, entry.Hash))
	}
	rec.HomeVersion++
	recRaw, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	batch.Put(boxKey(rec.ID), recRaw)
	if err := s.db.Write(batch, nil); err != nil {
		return err
	}
	s.emitHomeSetup(rec)
	return nil
}

// RotateMember issues a member a new secret. The replaced secrets stay valid
// for the rotation grace window; validUntil is its end (unix seconds).
func (s *Store) RotateMember(owner, feed, memberID string) (secret string, validUntil int64, err error) {
	if s.feeds.Load() == nil {
		return "", 0, ErrFeedsDisabled
	}
	lock := s.ownerLock(owner)
	lock.Lock()
	defer lock.Unlock()
	// A suspended feed may still rotate a secret, as a suspended queue may.
	rec, err := s.ownedFeed(owner, feed)
	if err != nil {
		return "", 0, err
	}
	if !validMemberID(memberID) {
		return "", 0, ErrNotFound
	}
	m, err := s.getMember(feed, memberID)
	if err != nil {
		return "", 0, err
	}
	now := s.now()
	batch := new(leveldb.Batch)
	kept := pruneSecrets(m.Secrets, now)
	for _, entry := range m.Secrets {
		if entry.ValidUntil != 0 && now >= entry.ValidUntil {
			batch.Delete(indexKey(feed, entry.Hash))
		}
	}
	if len(kept) >= maxSecretsPerBox {
		return "", 0, &RotationLimitError{RetryAfter: nextSecretExpiry(kept, now)}
	}
	secret, err = newSecret()
	if err != nil {
		return "", 0, err
	}
	validUntil = now + int64(s.opts.RotationGrace.Seconds())
	secrets := make([]secretEntry, 0, len(kept)+1)
	fresh := secretEntry{Hash: hashHex(secret)}
	secrets = append(secrets, fresh)
	for _, entry := range kept {
		if entry.ValidUntil == 0 {
			entry.ValidUntil = validUntil
		}
		secrets = append(secrets, entry)
	}
	m.Secrets = secrets
	raw, err := json.Marshal(m)
	if err != nil {
		return "", 0, err
	}
	batch.Put(memberKey(feed, memberID), raw)
	batch.Put(indexKey(feed, fresh.Hash), []byte(memberID))
	rec.HomeVersion++
	recRaw, err := json.Marshal(rec)
	if err != nil {
		return "", 0, err
	}
	batch.Put(boxKey(rec.ID), recRaw)
	if err := s.db.Write(batch, nil); err != nil {
		return "", 0, err
	}
	s.emitHomeSetup(rec)
	return secret, validUntil, nil
}

// ListMembers returns the feed's members for its owner, in ID order.
func (s *Store) ListMembers(owner, feed string) ([]MemberView, error) {
	if s.feeds.Load() == nil {
		return nil, ErrFeedsDisabled
	}
	if _, err := s.ownedFeed(owner, feed); err != nil {
		return nil, err
	}
	now := s.now()
	iter := s.db.NewIterator(util.BytesPrefix([]byte(prefixFeedMember+feed+"/")), nil)
	defer iter.Release()
	out := []MemberView{}
	for iter.Next() {
		var m member
		if json.Unmarshal(iter.Value(), &m) != nil {
			continue
		}
		v := MemberView{ID: m.ID, CreatedAt: m.CreatedAt}
		for _, entry := range m.Secrets {
			if entry.ValidUntil > now && entry.ValidUntil > v.PreviousValidTo {
				v.PreviousValidTo = entry.ValidUntil
			}
		}
		out = append(out, v)
	}
	return out, iter.Error()
}
