package content

import (
	"bytes"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

func TestContentCacheDefaultBudget(t *testing.T) {
	s := NewServer("", nil, nil, nil)
	if s.cacheMaxBytes != DefaultCacheMaxBytes {
		t.Fatalf("cache budget = %d, want %d", s.cacheMaxBytes, DefaultCacheMaxBytes)
	}
}

func TestContentCacheFloodEvictsOldestWithinBudget(t *testing.T) {
	const budget = 1 << 20
	s := NewServer("", nil, nil, nil)
	s.SetCacheMaxBytes(budget)
	for i := 0; i < 50; i++ {
		s.storeInscription(fmt.Sprintf("item-%02d", i), &inscription{
			ContentType: "application/octet-stream",
			Data:        bytes.Repeat([]byte{byte(i)}, (i%7+1)*7000),
			FetchedAt:   time.Now(),
		})
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.cacheBytes > budget {
		t.Fatalf("cache holds %d bytes, budget is %d", s.cacheBytes, budget)
	}
	if len(s.cache) > cacheMaxEntries {
		t.Fatalf("cache holds %d entries, limit is %d", len(s.cache), cacheMaxEntries)
	}
	if _, ok := s.cache["item-00"]; ok {
		t.Fatal("oldest entry survived the budget flood")
	}
	if _, ok := s.cache["item-49"]; !ok {
		t.Fatal("newest entry was unexpectedly evicted")
	}
}

func TestContentCacheCeilingServesWithoutCaching(t *testing.T) {
	const budget = 8 * 1024
	largeTXID, largeRaw := cacheTestTransaction(t, bytes.Repeat([]byte("x"), 200))
	smallTXID, smallRaw := cacheTestTransaction(t, []byte("cached"))
	s := NewServer("", cacheTestSource{txs: map[string]string{largeTXID: largeRaw, smallTXID: smallRaw}}, nil, nil)
	s.SetCacheMaxBytes(budget)

	large := serveCacheTest(t, s, largeTXID)
	if large.Code != http.StatusOK || large.Body.String() != string(bytes.Repeat([]byte("x"), 200)) {
		t.Fatalf("large response = %d %q", large.Code, large.Body.String())
	}
	s.mu.RLock()
	_, largeCached := s.cache[largeTXID+"_0"]
	s.mu.RUnlock()
	if largeCached {
		t.Fatal("item over one sixteenth of the budget was cached")
	}

	small := serveCacheTest(t, s, smallTXID)
	if small.Code != http.StatusOK || small.Body.String() != "cached" {
		t.Fatalf("small response = %d %q", small.Code, small.Body.String())
	}
	s.mu.RLock()
	_, smallCached := s.cache[smallTXID+"_0"]
	s.mu.RUnlock()
	if !smallCached {
		t.Fatal("item at or below the ceiling was not cached")
	}
}

func TestContentCacheReplacementAccountsExactly(t *testing.T) {
	s := NewServer("", nil, nil, nil)
	s.SetCacheMaxBytes(1 << 20)
	key := "replacement"
	s.storeInscription(key, &inscription{ContentType: "text/plain", Data: bytes.Repeat([]byte("a"), 100), FetchedAt: time.Now()})
	second := &inscription{ContentType: "text/plain", Data: bytes.Repeat([]byte("b"), 500), FetchedAt: time.Now()}
	s.storeInscription(key, second)

	want := inscriptionCacheSize(key, second)
	s.mu.RLock()
	defer s.mu.RUnlock()
	if len(s.cache) != 1 || s.cacheBytes != want {
		t.Fatalf("cache entries=%d bytes=%d, want 1 and %d", len(s.cache), s.cacheBytes, want)
	}
}

func TestContentCacheZeroServesWithoutCaching(t *testing.T) {
	txid, raw := cacheTestTransaction(t, []byte("not cached"))
	s := NewServer("", cacheTestSource{txs: map[string]string{txid: raw}}, nil, nil)
	s.SetCacheMaxBytes(0)
	response := serveCacheTest(t, s, txid)
	if response.Code != http.StatusOK || response.Body.String() != "not cached" {
		t.Fatalf("response = %d %q", response.Code, response.Body.String())
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if len(s.cache) != 0 || s.cacheBytes != 0 {
		t.Fatalf("zero-budget cache has %d entries and %d bytes", len(s.cache), s.cacheBytes)
	}
}

func TestContentCacheCountBound(t *testing.T) {
	s := NewServer("", nil, nil, nil)
	for i := 0; i <= cacheMaxEntries; i++ {
		s.storeInscription(fmt.Sprintf("tiny-%05d", i), &inscription{FetchedAt: time.Now()})
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if len(s.cache) != cacheMaxEntries {
		t.Fatalf("cache entries = %d, want %d", len(s.cache), cacheMaxEntries)
	}
	if _, ok := s.cache["tiny-00000"]; ok {
		t.Fatal("oldest tiny entry survived count eviction")
	}
}

func TestContentCacheDoesNotPinLargerBackingArray(t *testing.T) {
	s := NewServer("", nil, nil, nil)
	data := make([]byte, 4, 1024)
	copy(data, "data")
	s.storeInscription("slice", &inscription{Data: data, FetchedAt: time.Now()})
	s.mu.RLock()
	stored := s.cache["slice"].Data
	s.mu.RUnlock()
	if cap(stored) != len(stored) {
		t.Fatalf("cached data cap = %d, len = %d; it pins a larger buffer", cap(stored), len(stored))
	}
}

func TestContentCacheDoesNotAliasTailOfLargerBuffer(t *testing.T) {
	s := NewServer("", nil, nil, nil)
	buffer := make([]byte, 1024)
	tail := buffer[1020:]
	copy(tail, "data")
	if cap(tail) != len(tail) {
		t.Fatalf("test setup: tail cap = %d, len = %d", cap(tail), len(tail))
	}
	s.storeInscription("tail", &inscription{Data: tail, FetchedAt: time.Now()})
	s.mu.RLock()
	stored := s.cache["tail"].Data
	s.mu.RUnlock()
	if string(stored) != "data" {
		t.Fatalf("cached data = %q", stored)
	}
	if &stored[0] == &buffer[1020] {
		t.Fatal("cached data aliases the larger buffer it was cut from")
	}
}

func TestContentCacheConcurrentServesStayWithinBudget(t *testing.T) {
	transactions := make(map[string]string)
	keys := make([]string, 16)
	for i := range keys {
		var raw string
		keys[i], raw = cacheTestTransaction(t, bytes.Repeat([]byte{byte(i)}, 200))
		transactions[keys[i]] = raw
	}
	s := NewServer("", cacheTestSource{txs: transactions}, nil, nil)
	s.SetCacheMaxBytes(64 * 1024)

	errs := make(chan error, 64)
	var wg sync.WaitGroup
	for i := 0; i < 64; i++ {
		txid := keys[i%len(keys)]
		wg.Add(1)
		go func() {
			defer wg.Done()
			response := serveCacheTest(t, s, txid)
			if response.Code != http.StatusOK {
				errs <- fmt.Errorf("serve %s: status %d", txid, response.Code)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.cacheBytes > s.cacheMaxBytes {
		t.Fatalf("cache holds %d bytes, budget is %d", s.cacheBytes, s.cacheMaxBytes)
	}
}

type cacheTestSource struct{ txs map[string]string }

func (s cacheTestSource) FetchRawTx(txid string) (string, error) {
	raw, ok := s.txs[txid]
	if !ok {
		return "", errors.New("missing transaction")
	}
	return raw, nil
}

func cacheTestTransaction(t *testing.T, data []byte) (string, string) {
	t.Helper()
	script := buildBProtocolScript("19HxigV4QyBv3tHpQVcUEQyq1pzZVdoAut", data, "text/plain")
	tx := buildTestTx([][]byte{script})
	return realTxid(tx), fmt.Sprintf("%x", tx)
}

func serveCacheTest(t *testing.T, s *Server, txid string) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequest(http.MethodGet, "/content/"+txid, nil)
	request.SetPathValue("origin", txid)
	response := httptest.NewRecorder()
	s.ServeContent(response, request)
	return response
}
