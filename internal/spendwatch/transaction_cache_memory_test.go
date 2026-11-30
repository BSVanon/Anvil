package spendwatch

import (
	"context"
	"errors"
	"runtime"
	"sync"
	"testing"

	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

const maxMeasuredCacheHeapDelta = 24 << 20

type generatedCacheSource struct {
	mu sync.Mutex
	tx *transaction.Transaction
}

func (s *generatedCacheSource) set(tx *transaction.Transaction) {
	s.mu.Lock()
	s.tx = tx
	s.mu.Unlock()
}

func (s *generatedCacheSource) Tx(_ context.Context, txid string) (*transaction.Transaction, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx := s.tx
	s.tx = nil
	if tx == nil || tx.TxID().String() != txid {
		return nil, errors.New("missing transaction")
	}
	return tx, nil
}

func cacheGeneratedTransaction(cache *CachedTransactionSource, source *generatedCacheSource, sequence, scriptBytes int) (int, error) {
	tx := transaction.NewTransaction()
	tx.LockTime = uint32(sequence + 1)
	if scriptBytes >= 0 {
		locking := script.Script(make([]byte, scriptBytes))
		tx.AddOutput(&transaction.TransactionOutput{Satoshis: 1, LockingScript: &locking})
	}
	source.set(tx)
	got, err := cache.Tx(context.Background(), tx.TxID().String())
	if err != nil {
		return 0, err
	}
	return parsedTransactionBytes(got), nil
}

func settleCacheHeap() {
	runtime.Gosched()
	runtime.GC()
	runtime.Gosched()
	runtime.GC()
}

func measuredCacheRetention(t *testing.T, fill func(*CachedTransactionSource, *generatedCacheSource) int) (entries, accounted int, heapDelta int64) {
	t.Helper()
	source := &generatedCacheSource{}
	cache := NewCachedTransactionSource(source)
	settleCacheHeap()
	var empty runtime.MemStats
	runtime.ReadMemStats(&empty)

	oneWeight := fill(cache, source)
	entries, accounted = cache.cacheStats()
	if entries > parsedTransactionCacheMaxEntries || accounted > parsedTransactionCacheMaxBytes {
		t.Fatalf("entries=%d accounted bytes=%d exceed cache bounds", entries, accounted)
	}
	if oneWeight > 0 && accounted < parsedTransactionCacheMaxBytes-oneWeight {
		t.Fatalf("accounted bytes=%d, want within one %d-byte entry of the %d-byte bound", accounted, oneWeight, parsedTransactionCacheMaxBytes)
	}

	settleCacheHeap()
	var full runtime.MemStats
	runtime.ReadMemStats(&full)
	runtime.KeepAlive(source)
	runtime.KeepAlive(cache)
	return entries, accounted, int64(full.HeapAlloc) - int64(empty.HeapAlloc)
}

func assertMeasuredCacheAccounting(t *testing.T, entries, accounted int, heapDelta int64) {
	t.Helper()
	if heapDelta < 0 || heapDelta*2 > int64(accounted)*3 {
		t.Fatalf("%d entries retain %d HeapAlloc bytes for %d accounted bytes; want measured <= 1.5x accounted", entries, heapDelta, accounted)
	}
	t.Logf("cache retains %d parsed transactions using %d accounted bytes and %d measured HeapAlloc bytes", entries, accounted, heapDelta)
}

func TestParsedTransactionCacheMeasuredMemoryAtEntryBound(t *testing.T) {
	entries, accounted, heapDelta := measuredCacheRetention(t, func(cache *CachedTransactionSource, source *generatedCacheSource) int {
		for i := 0; i < parsedTransactionCacheMaxEntries; i++ {
			// A distinct empty SDK transaction is the smallest serialized
			// transaction the cache can actually receive and hash-check.
			if _, err := cacheGeneratedTransaction(cache, source, i, -1); err != nil {
				t.Fatal(err)
			}
		}
		return 0
	})
	if entries != parsedTransactionCacheMaxEntries {
		t.Fatalf("entries=%d, want count cap %d", entries, parsedTransactionCacheMaxEntries)
	}
	assertMeasuredCacheAccounting(t, entries, accounted, heapDelta)
}

func TestParsedTransactionCacheMeasuredMemoryAtByteBound(t *testing.T) {
	const scriptBytes = 128 << 10
	entries, accounted, heapDelta := measuredCacheRetention(t, func(cache *CachedTransactionSource, source *generatedCacheSource) int {
		var oneWeight int
		for i := 0; i < 300; i++ {
			weight, err := cacheGeneratedTransaction(cache, source, i, scriptBytes)
			if err != nil {
				t.Fatal(err)
			}
			oneWeight = weight
		}
		return oneWeight
	})
	assertMeasuredCacheAccounting(t, entries, accounted, heapDelta)
	if heapDelta > maxMeasuredCacheHeapDelta {
		t.Fatalf("HeapAlloc delta=%d bytes, want at most %d", heapDelta, maxMeasuredCacheHeapDelta)
	}
}
