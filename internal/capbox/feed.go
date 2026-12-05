package capbox

import (
	"errors"
	"sync"
	"unicode/utf8"
)

// The feed kind: one writer (the owner), many readers (members). The owner
// posts ciphertext, which the store keeps as opaque text and never parses.
// Each member holds a read secret of their own, stored only as its SHA-256,
// so the owner can revoke or rotate one without touching the others.
//
// Privacy boundary, in addition to the box rules in capbox.go:
//
//   - a post is never read beyond its size and UTF-8 check and is never
//     gossiped publicly; an opaque copy may go only to the owner's named homes;
//   - a reader's answer carries no member information; the owner alone maps a
//     member ID to a person, and the node stores no reader identity or
//     address;
//   - an unknown feed, wrong secret, revoked or expired secret, and a
//     suspended feed or owner all return ErrRefused after the same lookups.

// Feed errors.
var (
	ErrFeedLimit     = errors.New("capbox: feed limit reached")
	ErrMemberLimit   = errors.New("capbox: member limit reached")
	ErrFeedSuspended = errors.New("capbox: feed suspended")
	ErrFeedsDisabled = errors.New("capbox: feeds are not enabled")
	ErrFeedStoreFull = errors.New("capbox: node feed store is full")
)

// FeedOptions are the node-wide feed settings ([feeds] in the config). The
// per-feed values are the defaults a new feed gets and the ceilings its owner
// may lower them to.
type FeedOptions struct {
	MaxFeedsPerOwner  int
	MaxMembersPerFeed int
	MaxPostBytes      int
	MaxPostAgeSeconds int64
	MaxPostsPerFeed   int
	MaxBytesPerFeed   int64
	ReadPageMaxPosts  int
	ReadPageMaxBytes  int
	// MaxStoreBytes caps the ciphertext bytes all feeds on the node hold. A
	// post that would pass it is refused (ErrFeedStoreFull).
	MaxStoreBytes int64
}

// Defaults and bounds.
const (
	DefaultMaxFeedsPerOwner  = 16
	DefaultMaxMembersPerFeed = 256
	DefaultMaxPostBytes      = 64 << 10
	// MaxPostBytesCeiling bounds max_post_bytes, so the owner's post route can
	// bound its body at the worst-case JSON expansion.
	MaxPostBytesCeiling      = 256 << 10
	DefaultMaxPostAgeSeconds = 7 * 24 * 3600
	DefaultMaxPostsPerFeed   = 1000
	DefaultMaxBytesPerFeed   = 8 << 20
	DefaultReadPageMaxPosts  = 100
	DefaultReadPageMaxBytes  = 1 << 20
	DefaultMaxStoreBytes     = 1 << 30
	memberIDBytes            = 8
	feedPurgeBatch           = 512
)

func (o FeedOptions) normalized() FeedOptions {
	if o.MaxFeedsPerOwner <= 0 {
		o.MaxFeedsPerOwner = DefaultMaxFeedsPerOwner
	}
	if o.MaxMembersPerFeed <= 0 {
		o.MaxMembersPerFeed = DefaultMaxMembersPerFeed
	}
	if o.MaxPostBytes <= 0 {
		o.MaxPostBytes = DefaultMaxPostBytes
	}
	if o.MaxPostAgeSeconds <= 0 {
		o.MaxPostAgeSeconds = DefaultMaxPostAgeSeconds
	}
	if o.MaxPostsPerFeed <= 0 {
		o.MaxPostsPerFeed = DefaultMaxPostsPerFeed
	}
	if o.MaxBytesPerFeed <= 0 {
		o.MaxBytesPerFeed = DefaultMaxBytesPerFeed
	}
	if o.ReadPageMaxPosts <= 0 {
		o.ReadPageMaxPosts = DefaultReadPageMaxPosts
	}
	if o.ReadPageMaxBytes <= 0 {
		o.ReadPageMaxBytes = DefaultReadPageMaxBytes
	}
	if o.MaxStoreBytes <= 0 {
		o.MaxStoreBytes = DefaultMaxStoreBytes
	}
	return o
}

type feedState struct {
	opts FeedOptions
	hub  *feedHub
	// totalMu serializes every change of the node's stored feed bytes (see
	// feed_total.go). It is taken after an owner lock, never before one.
	totalMu sync.Mutex
}

// SetFeeds turns the feed kind on with opts. Call once at wiring, before the
// API serves. Without it every feed call answers ErrFeedsDisabled.
func (s *Store) SetFeeds(opts FeedOptions) {
	s.feeds.Store(&feedState{opts: opts.normalized(), hub: newFeedHub()})
}

// FeedsEnabled reports whether the feed kind is on.
func (s *Store) FeedsEnabled() bool { return s.feeds.Load() != nil }

// FeedSettings returns the effective feed settings (zero when feeds are off).
func (s *Store) FeedSettings() FeedOptions {
	if fs := s.feeds.Load(); fs != nil {
		return fs.opts
	}
	return FeedOptions{}
}

// feedMeta is the feed-kind part of a record.
type feedMeta struct {
	MaxAgeSeconds int64  `json:"max_age_seconds"`
	MaxPosts      int    `json:"max_posts"`
	MaxBytes      int64  `json:"max_bytes"`
	LastSeq       uint64 `json:"last_seq"`
	Posts         int    `json:"posts"`
	Bytes         int64  `json:"bytes"`
}

// FeedCreateOptions are the owner's per-feed retention choices. A nil field
// takes the node default.
type FeedCreateOptions struct {
	MaxAgeSeconds *int64 `json:"max_age_seconds,omitempty"`
	MaxPosts      *int   `json:"max_posts,omitempty"`
	MaxBytes      *int64 `json:"max_bytes,omitempty"`
}

// FeedView is what the owner sees of one feed. It holds no secret or hash.
type FeedView struct {
	ID            string `json:"id"`
	Kind          string `json:"kind"`
	CreatedAt     int64  `json:"created_at"`
	MaxAgeSeconds int64  `json:"max_age_seconds"`
	MaxPosts      int    `json:"max_posts"`
	MaxBytes      int64  `json:"max_bytes"`
	Suspended     bool   `json:"suspended"`
	StoredPosts   int    `json:"stored_posts"`
	StoredBytes   int64  `json:"stored_bytes"`
	Members       int    `json:"members"`
}

func countKind(recs []*record, kind string) int {
	n := 0
	for _, rec := range recs {
		if rec.Kind == kind {
			n++
		}
	}
	return n
}

// CreateFeed makes a feed for owner.
func (s *Store) CreateFeed(owner string, opts FeedCreateOptions) (FeedView, error) {
	fs := s.feeds.Load()
	if fs == nil {
		return FeedView{}, ErrFeedsDisabled
	}
	if !validOwner(owner) {
		return FeedView{}, ErrInvalidOwner
	}
	meta := &feedMeta{MaxAgeSeconds: fs.opts.MaxPostAgeSeconds, MaxPosts: fs.opts.MaxPostsPerFeed, MaxBytes: fs.opts.MaxBytesPerFeed}
	if v := opts.MaxAgeSeconds; v != nil {
		if *v < 1 || *v > fs.opts.MaxPostAgeSeconds {
			return FeedView{}, ErrInvalidOption
		}
		meta.MaxAgeSeconds = *v
	}
	if v := opts.MaxPosts; v != nil {
		if *v < 1 || *v > fs.opts.MaxPostsPerFeed {
			return FeedView{}, ErrInvalidOption
		}
		meta.MaxPosts = *v
	}
	if v := opts.MaxBytes; v != nil {
		if *v < 1 || *v > fs.opts.MaxBytesPerFeed {
			return FeedView{}, ErrInvalidOption
		}
		meta.MaxBytes = *v
	}
	lock := s.ownerLock(owner)
	lock.Lock()
	defer lock.Unlock()
	if s.has(suspendOwnerKey(owner)) {
		return FeedView{}, ErrOwnerSuspended
	}
	held, err := s.ownerRecords(owner)
	if err != nil {
		return FeedView{}, err
	}
	pending, err := s.countPendingHomeDeletes(owner, KindFeed)
	if err != nil {
		return FeedView{}, err
	}
	if countKind(held, KindFeed)+pending >= fs.opts.MaxFeedsPerOwner {
		return FeedView{}, ErrFeedLimit
	}
	rec := &record{Kind: KindFeed, Owner: owner, CreatedAt: s.now(), HomeVersion: 1,
		HomeFloor: homeFloorPointer(s.currentHomeFloor(owner)), Feed: meta}
	for {
		id, err := newID()
		if err != nil {
			return FeedView{}, err
		}
		if _, exists, err := s.getRecord(id); err != nil {
			return FeedView{}, err
		} else if !exists && !s.has(tombstoneKey(id)) {
			rec.ID = id
			break
		}
	}
	if err := s.putRecord(rec); err != nil {
		return FeedView{}, err
	}
	s.emitHomeSetup(rec)
	return s.feedView(rec), nil
}

// ListFeeds returns the owner's feeds, in ID order.
func (s *Store) ListFeeds(owner string) ([]FeedView, error) {
	if s.feeds.Load() == nil {
		return nil, ErrFeedsDisabled
	}
	if !validOwner(owner) {
		return nil, ErrInvalidOwner
	}
	recs, err := s.ownerRecords(owner)
	if err != nil {
		return nil, err
	}
	out := []FeedView{}
	for _, rec := range recs {
		if rec.Kind == KindFeed && rec.Feed != nil {
			out = append(out, s.feedView(rec))
		}
	}
	return out, nil
}

// ownedFeed returns the owner's feed record, or ErrNotFound. Callers hold the
// owner lock where they write.
func (s *Store) ownedFeed(owner, id string) (*record, error) {
	if !validOwner(owner) || !validID(id) {
		return nil, ErrNotFound
	}
	rec, ok, err := s.getRecord(id)
	if err != nil {
		return nil, err
	}
	if !ok || rec.Kind != KindFeed || rec.Owner != owner || rec.Feed == nil {
		return nil, ErrNotFound
	}
	return rec, nil
}

// ownedFeedActive is ownedFeed for an owner write: a suspended feed or owner
// refuses it.
func (s *Store) ownedFeedActive(owner, id string) (*record, error) {
	rec, err := s.ownedFeed(owner, id)
	if err != nil {
		return nil, err
	}
	if s.has(suspendBoxKey(id)) || s.has(suspendOwnerKey(owner)) {
		return nil, ErrFeedSuspended
	}
	return rec, nil
}

func (s *Store) feedView(rec *record) FeedView {
	return FeedView{
		ID: rec.ID, Kind: KindFeed, CreatedAt: rec.CreatedAt,
		MaxAgeSeconds: rec.Feed.MaxAgeSeconds, MaxPosts: rec.Feed.MaxPosts, MaxBytes: rec.Feed.MaxBytes,
		Suspended:   s.has(suspendBoxKey(rec.ID)) || s.has(suspendOwnerKey(rec.Owner)),
		StoredPosts: rec.Feed.Posts, StoredBytes: rec.Feed.Bytes, Members: s.memberCount(rec.ID),
	}
}

// validPostBody applies the box body rule to a post.
func validPostBody(body []byte, max int) error {
	if len(body) > max {
		return ErrBodyTooLarge
	}
	if len(body) == 0 || !utf8.Valid(body) {
		return ErrBodyInvalid
	}
	return nil
}
