package wallet

import (
	"strings"
	"sync"
	"time"

	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

// reconcileVerdictCacheTTL bounds how long an evidence entry answers once it
// is set. A dead verdict does not depend on it: it is held for the whole
// toolbox call that re-checks it (hold and release).
const reconcileVerdictCacheTTL = 15 * time.Minute

// reconcileVerdictCache holds this cycle's evidence about the transactions it
// examined, for the wallet services' status answers (the status override).
//
// It exists because the toolbox re-checks the network before it applies a
// double-spend failure, and a "known" answer to that re-check is not inert:
// it promotes the transaction (and a requeued transaction's change) as seen
// on the network. The toolbox reposts every waiting transaction to the
// broadcaster, so a broadcaster may report a transaction that can never be
// mined as received or seen between the reconciler's probe and the re-check.
//
// For a DOUBLE_SPEND_ATTEMPTED event the toolbox re-checks exactly one txid,
// the reported one: ProcessExternalTxStatusUpdate routes the event to
// applyExternalRejected, whose synthesized verdict is keyed by the event's
// txid alone, and confirmDoubleSpends asks GetStatusForTxIDs about those keys
// only (up to three times, a second apart), never about the competing txs.
// So before the reconciler reports T, it holds an "unknown" verdict for T
// (hold), and keeps it until the toolbox call returns (release). A held
// entry does not expire, is never evicted and survives a reset. The re-check
// runs inside that one call, so a restart between the report and the
// re-check cannot happen without ending both; the next reconciler holds the
// verdict again before it reports T again.
//
// Other entries come from the evidence of rows 2 to 4 of this cycle: mined
// at a depth of at least one for a checked proof, and known for a
// transaction spent on chain by itself or seen. They are reset at each
// cycle's start, expire, and give way to a hold when the cache is full; an
// evicted entry only sends the caller to its normal probe.
//
// StatusFor answers only the shapes the override contract allows: mined
// with a depth of at least one, known with depth 0, unknown with no depth.
type reconcileVerdictCache struct {
	mu      sync.Mutex
	limit   int
	ttl     time.Duration
	now     func() time.Time
	entries map[string]reconcileCacheEntry
}

type reconcileCacheEntry struct {
	status  wdk.ResultStatusForTxID
	depth   int
	expires time.Time
	held    bool // a dead verdict a toolbox call is re-checking
}

func newReconcileVerdictCache(limit int) *reconcileVerdictCache {
	return &reconcileVerdictCache{limit: max(limit, 1), ttl: reconcileVerdictCacheTTL, now: time.Now,
		entries: make(map[string]reconcileCacheEntry)}
}

// StatusFor answers a lowercase display-order txid the cache holds a current
// verdict for; false sends the caller to its normal probe.
func (c *reconcileVerdictCache) StatusFor(txid string) (wdk.TxStatusDetail, bool) {
	if c == nil {
		return wdk.TxStatusDetail{}, false
	}
	key := strings.ToLower(txid)
	c.mu.Lock()
	entry, ok := c.entries[key]
	if ok && !entry.held && !c.now().Before(entry.expires) {
		delete(c.entries, key)
		ok = false
	}
	c.mu.Unlock()
	if !ok {
		return wdk.TxStatusDetail{}, false
	}
	detail := wdk.TxStatusDetail{TxID: key, Status: entry.status.String()}
	switch {
	case entry.status == wdk.ResultStatusForTxIDMined && entry.depth >= 1:
		depth := entry.depth
		detail.Depth = &depth
	case entry.status == wdk.ResultStatusForTxIDKnown:
		depth := 0
		detail.Depth = &depth
	case entry.status == wdk.ResultStatusForTxIDNotFound:
	default:
		return wdk.TxStatusDetail{}, false
	}
	return detail, true
}

// reset drops the previous cycle's evidence. A held verdict stays.
func (c *reconcileVerdictCache) reset() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for key, entry := range c.entries {
		if !entry.held {
			delete(c.entries, key)
		}
	}
}

// set records rows 2 to 4 evidence: mined at depth >= 1, or known. Any other
// answer is refused, as is replacing a held verdict, and false is returned
// when the cache is full of other current entries.
func (c *reconcileVerdictCache) set(txid string, status wdk.ResultStatusForTxID, depth int) bool {
	switch {
	case status == wdk.ResultStatusForTxIDMined && depth >= 1:
	case status == wdk.ResultStatusForTxIDKnown:
		depth = 0
	default:
		return false
	}
	key := strings.ToLower(txid)
	c.mu.Lock()
	defer c.mu.Unlock()
	if entry, ok := c.entries[key]; ok && entry.held {
		return false
	}
	if !c.makeRoom(key, false) {
		return false
	}
	c.entries[key] = reconcileCacheEntry{status: status, depth: depth, expires: c.now().Add(c.ttl)}
	return true
}

// hold records "unknown" for a transaction about to be reported dead, held
// until release. It gives way to no entry but another hold: when every
// entry is held it reports false, and the failure is not reported.
func (c *reconcileVerdictCache) hold(txid string) bool {
	key := strings.ToLower(txid)
	c.mu.Lock()
	defer c.mu.Unlock()
	if entry, ok := c.entries[key]; ok && entry.held {
		return false // another call is re-checking it
	}
	if !c.makeRoom(key, true) {
		return false
	}
	c.entries[key] = reconcileCacheEntry{status: wdk.ResultStatusForTxIDNotFound, held: true}
	return true
}

// release ends a hold once the toolbox call returned. A failure the toolbox
// applied keeps answering "unknown" until it expires; otherwise the entry
// goes, and the caller's normal probe answers again.
func (c *reconcileVerdictCache) release(txid string, applied bool) {
	key := strings.ToLower(txid)
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[key]
	if !ok || !entry.held {
		return
	}
	if !applied {
		delete(c.entries, key)
		return
	}
	entry.held, entry.expires = false, c.now().Add(c.ttl)
	c.entries[key] = entry
}

// makeRoom reports whether key fits: it is already there, or there is room
// once expired entries go; a hold also evicts one unheld entry. Callers hold
// c.mu.
func (c *reconcileVerdictCache) makeRoom(key string, evict bool) bool {
	if _, ok := c.entries[key]; ok || len(c.entries) < c.limit {
		return true
	}
	now := c.now()
	for k, entry := range c.entries {
		if !entry.held && !now.Before(entry.expires) {
			delete(c.entries, k)
		}
	}
	if len(c.entries) < c.limit {
		return true
	}
	if evict {
		for k, entry := range c.entries {
			if !entry.held {
				delete(c.entries, k)
				return true
			}
		}
	}
	return false
}
