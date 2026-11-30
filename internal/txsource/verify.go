// Package txsource is the one place internal/content, internal/spv and
// internal/spendwatch read a raw transaction from a source outside this
// node's own P2P/ARC connections: a local folder the operator's own app
// has already written to (folder.go), and, failing that, a short ordered
// list of outside block explorers (providers.go). The same provider list
// also answers a spent-output status check for every configured provider
// (spent.go; internal/spendwatch is the one caller, and keeps its own
// built-in WhatsOnChain client, woc.go, only as a fallback for when no
// *Providers is configured there; both parse WhatsOnChain's reply with
// the one ParseWhatsOnChainSpent). Sharing this
// package means every caller paces and caps the same outside providers
// consistently, and a daily cap (Bitails) is enforced once process-wide,
// not once per call site.
package txsource

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/bsv-blockchain/go-sdk/chainhash"
)

// ErrMiss means a source has nothing usable for the requested txid right
// now: not present, too large to read, unreachable, or paced/capped.
// Callers treat it exactly like any other source failing — try the next
// one — never as a reason to stop, and never cache it: the operator's app,
// or an outside provider, may have something a moment later.
var ErrMiss = errors.New("txsource: no usable data for this txid")

// ErrMismatch wraps ErrMiss for the specific case of a source answering
// with bytes that do not hash to the requested txid. It is still a miss —
// the caller moves on to its next source — but internal/content
// additionally logs this specific case through its own existing
// per-source mismatch limiter (see internal/content/txid_verify.go),
// naming "tx_folder" as the source, matching how it already logs every
// other source's mismatch.
var ErrMismatch = fmt.Errorf("%w: fetched bytes do not hash to the requested txid", ErrMiss)

var txidPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

// ValidTxid reports whether s is exactly 64 lowercase hex characters — the
// only shape this package ever lets reach a filesystem path. A
// non-matching string (wrong length, uppercase, or containing anything
// else, including "." or "/") is rejected before any path is built, so a
// traversal attempt such as "../x" never touches the filesystem.
func ValidTxid(s string) bool {
	return txidPattern.MatchString(s)
}

// verifyBytes reports an error unless raw's double-SHA256, byte-reversed
// hash equals txid. This is the same computation internal/content's
// verifyTxidMatch makes (go-sdk's chainhash.DoubleHashH — the SDK's own
// primitive, not a reimplementation), done here directly on bytes rather
// than a hex string, since this package's two sources — a binary file, an
// HTTP body already hex-decoded — both already hold raw bytes.
func verifyBytes(raw []byte, txid string) error {
	got := TxID(raw)
	if !strings.EqualFold(got, txid) {
		return fmt.Errorf("%w: got %s want %s", ErrMismatch, got, txid)
	}
	return nil
}

// TxID returns raw's canonical transaction identifier. It is shared by the
// folder CLI and writer so a file's name is always checked the same way as a
// reader checks its bytes.
func TxID(raw []byte) string { return chainhash.DoubleHashH(raw).String() }

// onceLimiter logs at most one warning per key per interval — the same
// per-key rate-limited-warning shape internal/content's txidMismatchLimiter
// established, reused here for this package's own warnings (an oversize
// local file, a provider's mismatched bytes) so a persistently bad source
// cannot flood the log the way its bytes are kept from flooding the cache
// or a response.
type onceLimiter struct {
	mu       sync.Mutex
	last     map[string]time.Time
	interval time.Duration
}

func newOnceLimiter(interval time.Duration) *onceLimiter {
	return &onceLimiter{last: make(map[string]time.Time), interval: interval}
}

// allow reports whether the caller should log now for key, and if so,
// records that it did.
func (l *onceLimiter) allow(key string) bool {
	now := time.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	if last, ok := l.last[key]; ok && now.Sub(last) < l.interval {
		return false
	}
	l.last[key] = now
	return true
}
