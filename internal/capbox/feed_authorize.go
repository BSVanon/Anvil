package capbox

import (
	"encoding/hex"
	"encoding/json"
)

// dummyMemberRaw and dummyFeedRaw are decoded when no member or feed is
// found, so every refusal does the same two decodes and the same fixed number
// of secret comparisons (see FeedAuthorize). Each has the shape of a full
// stored value: the member holds the maximum number of secrets.
var (
	dummyMemberRaw = func() []byte {
		raw, _ := json.Marshal(member{ID: dummyMemberID, CreatedAt: 1, Secrets: []secretEntry{
			{Hash: dummyHashHex},
			{Hash: dummyHashHex, ValidUntil: 1},
			{Hash: dummyHashHex, ValidUntil: 1},
			{Hash: dummyHashHex, ValidUntil: 1},
		}})
		return raw
	}()
	dummyFeedRaw = func() []byte {
		raw, _ := json.Marshal(record{
			ID: dummyID, Kind: KindFeed, Owner: dummyOwner, CreatedAt: 1,
			Feed: &feedMeta{
				MaxAgeSeconds: DefaultMaxPostAgeSeconds, MaxPosts: DefaultMaxPostsPerFeed,
				MaxBytes: DefaultMaxBytesPerFeed, LastSeq: 1, Posts: 1, Bytes: 1,
			},
		})
		return raw
	}()
)

// FeedAuthorize is the reader's check: the feed exists, is not suspended (nor
// its owner), and secret is a live secret of one of its members. Every
// failure is ErrRefused, after the same reads, the same two JSON decodes (the
// member and the feed record, a dummy of the same shape standing in for a
// missing one) and the same constant-time comparisons: an unknown feed, a
// wrong, revoked or expired secret and a suspended feed cost the same work. It
// holds no lock and writes nothing, so a revoke is seen by the next call.
func (s *Store) FeedAuthorize(id, secret string) error {
	if s.feeds.Load() == nil {
		return ErrRefused
	}
	wellFormed := validID(id)
	lookup := id
	if !wellFormed {
		lookup = dummyID
	}
	presented := hashSecret(secret)
	hash := hex.EncodeToString(presented[:])
	memberID, idxErr := s.db.Get(indexKey(lookup, hash), nil)
	if idxErr != nil {
		memberID = []byte(dummyMemberID)
	}
	memberRaw, memErr := s.db.Get(memberKey(lookup, string(memberID)), nil)
	if memErr != nil {
		memberRaw = dummyMemberRaw
	}
	var m member
	s.noteAuthorizationWork(authorizationDecode)
	memberOK := json.Unmarshal(memberRaw, &m) == nil
	if !memberOK {
		m = member{}
	}
	recRaw, recErr := s.db.Get(boxKey(lookup), nil)
	if recErr != nil {
		recRaw = dummyFeedRaw
	}
	var rec record
	s.noteAuthorizationWork(authorizationDecode)
	recOK := json.Unmarshal(recRaw, &rec) == nil
	if !recOK {
		rec = record{Owner: dummyOwner}
	}
	now := s.now()
	matched := matchSecretWithHook(presented, m.Secrets, now, func() { s.noteAuthorizationWork(authorizationCompare) })
	boxSuspended := s.has(suspendBoxKey(lookup))
	ownerSuspended := s.has(suspendOwnerKey(rec.Owner))
	ok := wellFormed && idxErr == nil && memErr == nil && memberOK && matched &&
		recErr == nil && recOK && rec.Kind == KindFeed && rec.Feed != nil && !boxSuspended && !ownerSuspended
	if !ok {
		return ErrRefused
	}
	return nil
}
