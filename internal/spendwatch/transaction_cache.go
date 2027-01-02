package spendwatch

import (
	"container/list"
	"context"
	"errors"
	"strings"
	"sync"
	"time"
	"unsafe"

	"github.com/bsv-blockchain/go-sdk/transaction"
	"golang.org/x/sync/singleflight"
)

const (
	parsedTransactionCacheTTL        = 10 * time.Second
	parsedTransactionCacheMaxEntries = 256
	parsedTransactionCacheMaxBytes   = 16 << 20
	// parsedTransactionCacheEntryOverhead accounts for the txid string, map
	// slot, entry, list element, and their allocator overhead.
	parsedTransactionCacheEntryOverhead = 256
)

// TransactionHeightSource establishes the script-rule height for a fetched
// transaction. A returned mined height must already be proven against this
// node's own headers; an unmined transaction uses the current-era height.
type TransactionHeightSource interface {
	TransactionHeight(context.Context, string, *transaction.Transaction) (uint32, error)
}

// TransactionWithHeightSource fetches a parsed transaction and establishes
// its script height in the same source walk. The node wiring uses it so height
// verification never adds another provider call.
// Success requires a node-proven mined height or UnminedTransactionHeight
// from a known-unmined status.
type TransactionWithHeightSource interface {
	TransactionWithHeight(context.Context, string) (*transaction.Transaction, uint32, error)
}

// CachedTransactionSource shares a short-lived parsed transaction between all
// spend checks using one source. Entries are FIFO-evicted and bounded both by
// count and by an estimate of the heap they retain. Transaction ancestry is
// detached before insertion because spend verification needs only the named
// transaction, its outputs, and its own merkle path.
type CachedTransactionSource struct {
	source TransactionSource
	flight singleflight.Group

	mu      sync.Mutex
	entries map[string]*parsedTransactionEntry
	order   *list.List
	bytes   int
}

type parsedTransactionEntry struct {
	tx        *transaction.Transaction
	expires   time.Time
	bytes     int
	height    uint32
	heightSet bool
	element   *list.Element
}

// NewCachedTransactionSource wraps source with transaction-level single-flight
// and the bounded parsed-transaction cache used by the process's verifier.
func NewCachedTransactionSource(source TransactionSource) *CachedTransactionSource {
	return &CachedTransactionSource{
		source:  source,
		entries: make(map[string]*parsedTransactionEntry),
		order:   list.New(),
	}
}

// Tx returns one parsed transaction. Concurrent misses for a txid share the
// source call, which is the fetch-and-parse operation in the node wiring.
func (c *CachedTransactionSource) Tx(ctx context.Context, txid string) (*transaction.Transaction, error) {
	if c == nil || c.source == nil {
		return nil, errors.New("transaction source is unavailable")
	}
	txid = strings.ToLower(txid)
	if tx := c.cached(txid, time.Now()); tx != nil {
		return tx, nil
	}
	result := c.flight.DoChan("tx:"+txid, func() (interface{}, error) {
		flightCtx, cancel := sharedTransactionWorkContext(ctx)
		defer cancel()
		if tx := c.cached(txid, time.Now()); tx != nil {
			return tx, nil
		}
		var tx *transaction.Transaction
		var height uint32
		var heightSet bool
		var err error
		if combined, ok := c.source.(TransactionWithHeightSource); ok {
			tx, height, err = fetchVerificationTransactionWithHeight(flightCtx, combined, txid)
			heightSet = err == nil
		} else {
			tx, err = fetchVerificationTransaction(flightCtx, c.source, txid)
		}
		if err != nil || tx == nil {
			return tx, err
		}
		if tx.TxID().String() != txid {
			return nil, errors.New("transaction source returned a different txid")
		}
		compactSpendTransaction(tx)
		c.insert(txid, tx, height, heightSet, time.Now())
		return tx, nil
	})
	select {
	case <-ctx.Done():
		trackDetachedCacheFlight(ctx, result)
		return nil, ctx.Err()
	case got := <-result:
		if got.Err != nil {
			return nil, got.Err
		}
		return got.Val.(*transaction.Transaction), nil
	}
}

// TransactionHeight shares height establishment for the same cached
// transaction. The wrapped source remains responsible for proving mined
// heights against this node's headers.
func (c *CachedTransactionSource) TransactionHeight(ctx context.Context, txid string, tx *transaction.Transaction) (uint32, error) {
	if c == nil || c.source == nil {
		return 0, errors.New("transaction source is unavailable")
	}
	txid = strings.ToLower(txid)
	if height, ok := c.cachedHeight(txid, tx); ok {
		return height, nil
	}
	heights, ok := c.source.(TransactionHeightSource)
	if !ok {
		return 0, errors.New("transaction height source is unavailable")
	}
	result := c.flight.DoChan("height:"+txid, func() (interface{}, error) {
		flightCtx, cancel := sharedTransactionWorkContext(ctx)
		defer cancel()
		if height, ok := c.cachedHeight(txid, tx); ok {
			return height, nil
		}
		height, err := fetchVerificationHeight(flightCtx, heights, txid, tx)
		if err == nil {
			c.rememberHeight(txid, tx, height)
		}
		return height, err
	})
	select {
	case <-ctx.Done():
		trackDetachedCacheFlight(ctx, result)
		return 0, ctx.Err()
	case got := <-result:
		if got.Err != nil {
			return 0, got.Err
		}
		return got.Val.(uint32), nil
	}
}

func sharedTransactionWorkContext(leader context.Context) (context.Context, context.CancelFunc) {
	deadline, ok := leader.Value(spendVerificationDeadlineKey{}).(time.Time)
	if !ok {
		deadline = time.Now().Add(spendVerificationTimeout)
	}
	return context.WithDeadline(context.WithoutCancel(leader), deadline)
}

func (c *CachedTransactionSource) cached(txid string, now time.Time) *transaction.Transaction {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry := c.entries[txid]
	if entry == nil {
		return nil
	}
	if !now.Before(entry.expires) {
		c.remove(entry)
		return nil
	}
	return entry.tx
}

func (c *CachedTransactionSource) insert(txid string, tx *transaction.Transaction, height uint32, heightSet bool, now time.Time) {
	weight := parsedTransactionBytes(tx)
	if weight > parsedTransactionCacheMaxBytes {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if old := c.entries[txid]; old != nil {
		c.remove(old)
	}
	for front := c.order.Front(); front != nil; front = c.order.Front() {
		entry := c.entries[front.Value.(string)]
		if entry != nil && now.Before(entry.expires) {
			break
		}
		if entry != nil {
			c.remove(entry)
		} else {
			c.order.Remove(front)
		}
	}
	for len(c.entries) >= parsedTransactionCacheMaxEntries || c.bytes+weight > parsedTransactionCacheMaxBytes {
		front := c.order.Front()
		if front == nil {
			break
		}
		c.remove(c.entries[front.Value.(string)])
	}
	entry := &parsedTransactionEntry{
		tx: tx, expires: now.Add(parsedTransactionCacheTTL), bytes: weight,
		height: height, heightSet: heightSet,
	}
	entry.element = c.order.PushBack(txid)
	c.entries[txid] = entry
	c.bytes += weight
}

func (c *CachedTransactionSource) remove(entry *parsedTransactionEntry) {
	if entry == nil {
		return
	}
	delete(c.entries, entry.element.Value.(string))
	c.order.Remove(entry.element)
	c.bytes -= entry.bytes
}

func (c *CachedTransactionSource) cachedHeight(txid string, tx *transaction.Transaction) (uint32, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry := c.entries[txid]
	if entry == nil || entry.tx != tx || !time.Now().Before(entry.expires) {
		return 0, false
	}
	return entry.height, entry.heightSet
}

func (c *CachedTransactionSource) rememberHeight(txid string, tx *transaction.Transaction, height uint32) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if entry := c.entries[txid]; entry != nil && entry.tx == tx && time.Now().Before(entry.expires) {
		entry.height, entry.heightSet = height, true
	}
}

func (c *CachedTransactionSource) cacheStats() (entries, bytes int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.entries), c.bytes
}

func compactSpendTransaction(tx *transaction.Transaction) {
	for _, input := range tx.Inputs {
		if input == nil {
			continue
		}
		input.SourceTransaction = nil
		input.SetSourceTxOutput(nil)
		input.UnlockingScriptTemplate = nil
	}
}

// parsedTransactionBytes estimates the retained heap, including serialized
// scripts and proof bytes plus the Go objects and pointer slices around them.
func parsedTransactionBytes(tx *transaction.Transaction) int {
	if tx == nil {
		return 0
	}
	bytes := parsedTransactionCacheEntryOverhead + int(unsafe.Sizeof(*tx)) + len(tx.Bytes())
	bytes += cap(tx.Inputs)*int(unsafe.Sizeof((*transaction.TransactionInput)(nil))) + cap(tx.Outputs)*int(unsafe.Sizeof((*transaction.TransactionOutput)(nil)))
	for _, input := range tx.Inputs {
		if input == nil {
			continue
		}
		bytes += int(unsafe.Sizeof(*input))
		if input.SourceTXID != nil {
			bytes += int(unsafe.Sizeof(*input.SourceTXID))
		}
		if input.UnlockingScript != nil {
			bytes += int(unsafe.Sizeof(*input.UnlockingScript))
		}
	}
	for _, output := range tx.Outputs {
		if output == nil {
			continue
		}
		bytes += int(unsafe.Sizeof(*output))
		if output.LockingScript != nil {
			bytes += int(unsafe.Sizeof(*output.LockingScript))
		}
	}
	if path := tx.MerklePath; path != nil {
		bytes += int(unsafe.Sizeof(*path)) + len(path.Bytes()) + cap(path.Path)*int(unsafe.Sizeof([]*transaction.PathElement{}))
		for _, level := range path.Path {
			bytes += cap(level) * int(unsafe.Sizeof((*transaction.PathElement)(nil)))
			for _, element := range level {
				if element == nil {
					continue
				}
				bytes += int(unsafe.Sizeof(*element))
				if element.Hash != nil {
					bytes += int(unsafe.Sizeof(*element.Hash))
				}
			}
		}
	}
	return bytes
}
