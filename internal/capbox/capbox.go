// Package capbox is the capability box store: boxes an owner creates on this
// node and that anyone holding the box's secret can use without logging in.
//
// A box has a kind. This release builds the queue kind only: many senders, one
// reader (the owner). A send to a queue lands in the owner's messagebox on
// this node, through the messagebox store's own insert API (the Sink). The
// record carries Kind so a later kind (a feed: one writer, many readers) adds
// its own fields and routes without a schema break.
//
// Privacy boundary. The store keeps the metadata the protocol needs and
// nothing more:
//
//   - a secret is stored only as its SHA-256 and compared in constant time;
//   - no sender identity is stored: a queue message's sender is the queue
//     reference "queue:<id>", which only the owner can map;
//   - a secure-on-first-use binding is stored as a node-keyed digest of the
//     sender's signing key, never the key;
//   - this package logs nothing about a request, and one fixed line when the
//     startup sweep of retired quote bindings fails: no client address, secret, destination or
//     body ever reaches a log line from here.
//
// Unknown, revoked, expired, suspended and wrong-secret sends all return
// ErrRefused, after the same lookups and hashing. Limits (rate, quota) are
// checked only after the secret has passed. Sends are never forwarded or
// gossiped: the store has no mesh dependency at all.
package capbox

import (
	"errors"
	"fmt"
	"time"
)

// Kinds and modes.
const (
	KindQueue = "queue"
	KindFeed  = "feed"

	// ModeCapability is the default: the secret is the only credential.
	ModeCapability = "capability"
	// ModePaid admits a sender that paid the node and presents a one-use quote.
	ModePaid = "paid"
)

// Sizes.
const (
	// IDBytes is the random part of a box ID (128 bits), hex-encoded.
	IDBytes = 16
	// SecretBytes is the random part of a secret (256 bits), hex-encoded.
	SecretBytes = 32
	// MaxBodyBytes is the largest queue send body (1 MiB), the messagebox
	// body cap.
	MaxBodyBytes = 1 << 20
	// MaxMessageBoxBytes bounds the message box name, as the messagebox does.
	MaxMessageBoxBytes = 128
	// maxSecretsPerBox bounds the secrets kept: the current one plus the
	// ones still inside their rotation grace window.
	maxSecretsPerBox = 4
)

// SenderPrefix starts the sender field of every queue message.
const SenderPrefix = "queue:"

// Errors. ErrRefused is the one answer for every send that fails the
// existence, state or secret checks.
var (
	ErrRefused           = errors.New("capbox: refused")
	ErrRateLimited       = errors.New("capbox: rate limited")
	ErrQueueFull         = errors.New("capbox: queue full")
	ErrSenderSignature   = errors.New("capbox: sender signature required")
	ErrBodyInvalid       = errors.New("capbox: body must be non-empty UTF-8 text")
	ErrBodyTooLarge      = errors.New("capbox: body too large")
	ErrNotFound          = errors.New("capbox: not found")
	ErrBoxLimit          = errors.New("capbox: box limit reached")
	ErrRotationLimit     = errors.New("capbox: live-secret limit reached")
	ErrInvalidOption     = errors.New("capbox: invalid option")
	ErrSecureFirstUsePay = errors.New("capbox: secure-on-first-use is refused on paid queues")
	ErrOwnerSuspended    = errors.New("capbox: owner suspended")
	ErrInvalidOwner      = errors.New("capbox: invalid owner")
	ErrUnavailable       = errors.New("capbox: store unavailable")
)

// RotationLimitError tells an authenticated owner how long remains before an
// expired grace secret can be pruned and another rotation can proceed.
type RotationLimitError struct {
	RetryAfter time.Duration
}

func (e *RotationLimitError) Error() string {
	return fmt.Sprintf("%v; retry in %s", ErrRotationLimit, e.RetryAfter)
}

func (e *RotationLimitError) Unwrap() error { return ErrRotationLimit }

// Options are the node-wide settings ([capbox] in the config).
type Options struct {
	RotationGrace     time.Duration
	MaxBoxesPerOwner  int
	OwnerMaxBytes     int64
	BoxRatePerMinute  int   // default and ceiling of a box's rate
	BoxMaxMessages    int   // default and ceiling of a box's stored messages
	BoxMaxBytes       int64 // default and ceiling of a box's stored bytes
	DefaultMessageBox string
	SignatureWindow   time.Duration // accepted clock skew of a signed send
	// Claim pool limits (pool.go). Zero selects the default.
	PoolsPerOwner            int
	PoolMaxItems             int
	PoolMaxItemBytes         int
	PoolClaimsPerMinute      int
	PoolClaimsPerIPPerMinute int
	PoolOwnerMaxBytes        int64 // one owner's stored pool bytes
	PoolMaxStoreBytes        int64 // the node's stored pool bytes
	TollQuoteTTL             time.Duration
	TollQuotesPerMinute      int // per queue
	TollQuotesPerIPPerMinute int // per client address
	TollForbiddenScript      []byte
	TollMaxBindings          int          // stored quote bindings; default DefaultTollMaxBindings
	TollMaxBindingsPerOwner  int          // one owner's share of them; default DefaultTollMaxBindingsPerOwner
	testSweepError           func() error // test hook: a failure the startup sweep reports
	testCountError           func() error // test hook: a failure of the toll binding count
	Now                      func() time.Time
}

// Defaults for Options fields left zero.
const (
	DefaultRotationGrace     = 600 * time.Second
	DefaultMaxBoxesPerOwner  = 32
	DefaultOwnerMaxBytes     = 64 << 20
	DefaultBoxRatePerMinute  = 60
	DefaultBoxMaxMessages    = 1000
	DefaultBoxMaxBytes       = 16 << 20
	DefaultMessageBox        = "queue"
	DefaultSignatureWindow   = 300 * time.Second
	DefaultTollQuoteTTL      = 300 * time.Second
	DefaultTollQuotesPerMin  = 60
	DefaultTollQuotesPerIP   = 20
	defaultLimiterIdleExpiry = 10 * time.Minute
)

func (o Options) normalized() Options {
	if o.RotationGrace <= 0 {
		o.RotationGrace = DefaultRotationGrace
	}
	if o.MaxBoxesPerOwner <= 0 {
		o.MaxBoxesPerOwner = DefaultMaxBoxesPerOwner
	}
	if o.OwnerMaxBytes <= 0 {
		o.OwnerMaxBytes = DefaultOwnerMaxBytes
	}
	if o.BoxRatePerMinute <= 0 {
		o.BoxRatePerMinute = DefaultBoxRatePerMinute
	}
	if o.BoxMaxMessages <= 0 {
		o.BoxMaxMessages = DefaultBoxMaxMessages
	}
	if o.BoxMaxBytes <= 0 {
		o.BoxMaxBytes = DefaultBoxMaxBytes
	}
	if o.DefaultMessageBox == "" {
		o.DefaultMessageBox = DefaultMessageBox
	}
	if o.SignatureWindow <= 0 {
		o.SignatureWindow = DefaultSignatureWindow
	}
	if o.TollQuoteTTL <= 0 {
		o.TollQuoteTTL = DefaultTollQuoteTTL
	}
	if o.TollQuotesPerMinute <= 0 {
		o.TollQuotesPerMinute = DefaultTollQuotesPerMin
	}
	if o.TollQuotesPerIPPerMinute <= 0 {
		o.TollQuotesPerIPPerMinute = DefaultTollQuotesPerIP
	}
	if o.TollMaxBindings <= 0 {
		o.TollMaxBindings = DefaultTollMaxBindings
	}
	if o.TollMaxBindingsPerOwner <= 0 {
		o.TollMaxBindingsPerOwner = DefaultTollMaxBindingsPerOwner
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	o.TollForbiddenScript = append([]byte(nil), o.TollForbiddenScript...)
	return o.normalizePool()
}

// Sink is where a queue send lands: the owner's messagebox. Deliver stores
// one message through the messagebox store's insert API and returns the
// node-made message ID; toll is the node-set receipt of a paid toll send and
// nil otherwise. Usage reads how many messages and bytes a sender
// holds in the recipient's boxes (the messagebox's own per-pair counter).
type Sink interface {
	Deliver(recipient, messageBox, sender string, body []byte, toll *TollReceipt) (string, error)
	Usage(sender, recipient string) (messages, bytes int64, err error)
}

// Delivery error classes a Sink returns (wrapped), so the store can answer
// with one quota error without knowing the sink's own errors.
var (
	ErrSinkFull = errors.New("capbox: sink full")
)

// Sender is the sender field of every message sent to queue id.
func Sender(id string) string { return SenderPrefix + id }

// secretEntry is one accepted secret, stored as its SHA-256 (hex).
// ValidUntil is zero for the current secret, or the end of the rotation
// grace window (unix seconds) for a replaced one.
type secretEntry struct {
	Hash       string `json:"hash"`
	ValidUntil int64  `json:"valid_until,omitempty"`
}

// record is a box as stored. Kind selects which fields apply; a later kind
// adds fields of its own. Mode is a queue field.
type record struct {
	ID             string           `json:"id"`
	Kind           string           `json:"kind"`
	Owner          string           `json:"owner"`
	HomeVersion    uint64           `json:"home_version,omitempty"`
	HomeFloor      *homeEgressFloor `json:"home_floor,omitempty"`
	Mode           string           `json:"mode,omitempty"`
	MessageBox     string           `json:"message_box,omitempty"`
	CreatedAt      int64            `json:"created_at"`
	ExpiresAt      int64            `json:"expires_at,omitempty"`
	RevokedAt      int64            `json:"revoked_at,omitempty"`
	Secrets        []secretEntry    `json:"secrets"`
	RatePerMinute  int              `json:"rate_per_minute"`
	MaxMessages    int              `json:"max_messages"`
	MaxBytes       int64            `json:"max_bytes"`
	SecureFirstUse bool             `json:"secure_first_use,omitempty"`
	// BoundKeyHash retains its round-one JSON name so an existing binding is
	// never mistaken for an unbound queue. New values are HMAC-SHA-256 digests.
	BoundKeyHash string `json:"bound_key_hash,omitempty"`
	TollSats     uint64 `json:"toll_sats,omitempty"`
	TollPoolID   string `json:"toll_pool_id,omitempty"`
	// Feed holds the feed-kind fields (feed.go); nil on a queue.
	Feed *feedMeta `json:"feed,omitempty"`
}

func (r *record) expired(now int64) bool { return r.ExpiresAt != 0 && now >= r.ExpiresAt }

// live reports whether the box accepts sends, before suspension.
func (r *record) live(now int64) bool { return r.RevokedAt == 0 && !r.expired(now) }
