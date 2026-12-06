package capbox

// Paid queue tolls. A quote consumes one owner-published BRC-29 key ID,
// derives the locking script for the owner from it and durably binds both
// before returning. The node stores no key material and never tries to
// internalize the owner's output: it hands the owner a receipt with the
// message instead (TollReceipt).

import (
	"encoding/binary"
	"encoding/hex"
	"errors"
	"sync"
)

const (
	// MaxTollSats is the maximum number of satoshis that can exist.
	MaxTollSats               = uint64(2_100_000_000_000_000)
	prefixTollQuote           = "tq/"
	tollQueueLimiterCapacity  = 4096
	tollClientLimiterCapacity = 1024

	// DefaultTollMaxBindings is the default bound on stored quote bindings.
	DefaultTollMaxBindings = 100000
	// tollCapRetryAfter is the Retry-After, in seconds, of a quote refused at
	// the binding cap.
	tollCapRetryAfter = 60
)

var (
	ErrTollScriptInvalid = errors.New("capbox: toll item is not a valid BRC-29 key ID")
	ErrTollPoolEmpty     = errors.New("capbox: toll pool empty")
	ErrQuoteLimited      = errors.New("capbox: toll quote rate limited")
	ErrQuoteInvalid      = errors.New("capbox: toll quote invalid")
	ErrQuoteExpired      = errors.New("capbox: toll quote expired")
	ErrQuoteUsed         = errors.New("capbox: toll quote used")
	ErrTollUnpaid        = errors.New("capbox: toll output missing or underpaid")
)

type tollState struct {
	queue *rateLimiter
	ip    *rateLimiter

	// bindings is the exact number of stored quote bindings, equal to the
	// number of expiry-index keys (toll_sweep.go).
	countMu  sync.Mutex
	bindings int
	// countUnknown is set while the index could not be counted; bindings
	// then holds the cap and quotes are refused (toll_count.go).
	countUnknown bool
}

func (s *Store) initTolls() {
	s.tolls.queue = newRateLimiter(s.opts.Now, tollQueueLimiterCapacity)
	s.tolls.ip = newRateLimiter(s.opts.Now, tollClientLimiterCapacity)
}

type QuoteLimitedError struct{ RetryAfter int64 }

func (e *QuoteLimitedError) Error() string { return ErrQuoteLimited.Error() }
func (e *QuoteLimitedError) Unwrap() error { return ErrQuoteLimited }

// TollQuote is the public, one-use payment instruction for a paid queue.
type TollQuote struct {
	ID        string
	QueueID   string
	TollSats  uint64
	Script    []byte
	ExpiresAt int64
}

// tollQuoteRecord is a binding as stored. KeyID is the pool item the script
// was derived from; RetireAt is when the binding is retired (ExpiresAt plus
// one quote TTL) and the key of its expiry-index entry.
type tollQuoteRecord struct {
	Script    []byte `json:"script,omitempty"`
	KeyID     string `json:"key_id,omitempty"`
	ExpiresAt int64  `json:"expires_at"`
	RetireAt  int64  `json:"retire_at"`
	Used      bool   `json:"used"`
}

func tollQuotePrefix(queue string) []byte { return []byte(prefixTollQuote + queue + "/") }
func tollQuoteKey(queue, quote string) []byte {
	return []byte(prefixTollQuote + queue + "/" + quote)
}

func quoteLimited(waitDuration interface{ Seconds() float64 }) *QuoteLimitedError {
	seconds := int64(waitDuration.Seconds())
	if seconds < 1 {
		seconds = 1
	}
	return &QuoteLimitedError{RetryAfter: seconds}
}

func (s *Store) newTollQuoteID(queue string, tollSats uint64) (string, error) {
	for {
		random, err := randomHex(IDBytes)
		if err != nil {
			return "", err
		}
		raw, err := hex.DecodeString(random)
		if err != nil {
			return "", err
		}
		// Bind the quoted amount without adding it to the private quote
		// record, whose fields stay script, key ID, expiry and used only.
		binary.BigEndian.PutUint64(raw[:8], tollSats)
		id := hex.EncodeToString(raw)
		if exists, err := s.db.Has(tollQuoteKey(queue, id), nil); err != nil {
			return "", err
		} else if !exists {
			return id, nil
		}
	}
}

func quotedTollSats(quoteID string) (uint64, bool) {
	if !validID(quoteID) {
		return 0, false
	}
	raw, err := hex.DecodeString(quoteID)
	if err != nil || len(raw) != IDBytes {
		return 0, false
	}
	return binary.BigEndian.Uint64(raw[:8]), true
}
