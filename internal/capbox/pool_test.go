package capbox

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	poolOwner  = "02" + "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	poolOwner2 = "03" + "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

// bigPool opens a store whose claim limits never bite, so the claim tests
// measure the item rules and not the limiters.
func bigPool(t *testing.T, opts Options) (*Store, *testClock) {
	t.Helper()
	clock := &testClock{t: time.Unix(1_800_000_000, 0)}
	if opts.Now == nil {
		opts.Now = clock.Now
	}
	if opts.PoolClaimsPerMinute == 0 {
		opts.PoolClaimsPerMinute = 1_000_000
	}
	if opts.PoolClaimsPerIPPerMinute == 0 {
		opts.PoolClaimsPerIPPerMinute = 1_000_000
	}
	if opts.PoolMaxItems == 0 {
		opts.PoolMaxItems = 5000
	}
	s, err := Open(t.TempDir(), opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s, clock
}

func publishN(t *testing.T, s *Store, owner, pool string, n int) map[string]bool {
	t.Helper()
	want := map[string]bool{}
	items := make([][]byte, n)
	for i := range items {
		items[i] = []byte(fmt.Sprintf("item-%05d", i))
		want[string(items[i])] = true
	}
	if _, err := s.PublishItems(owner, pool, items); err != nil {
		t.Fatal(err)
	}
	return want
}

func newPool(t *testing.T, s *Store, owner string) string {
	t.Helper()
	view, err := s.CreatePool(owner)
	if err != nil {
		t.Fatal(err)
	}
	return view.ID
}

func newCapability(t *testing.T, s *Store, owner string, opts QueueOptions) string {
	t.Helper()
	_, secret, err := s.Create(owner, opts)
	if err != nil {
		t.Fatal(err)
	}
	return secret
}

func TestPoolAnonymousClaimsLeaveSingleUseItemsIntact(t *testing.T) {
	s, _ := bigPool(t, Options{})
	pool := newPool(t, s, poolOwner)
	publishN(t, s, poolOwner, pool, 50)
	if err := s.SetFallback(poolOwner, pool, []byte("shared")); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 1000; i++ {
		got, err := s.Claim(ClaimRequest{Pool: pool, Client: "c"})
		if err != nil || got.Kind != ClaimFallback || string(got.Item) != "shared" {
			t.Fatalf("claim %d = %+v, %v", i, got, err)
		}
	}
	detail, err := s.PoolItems(poolOwner, pool)
	if err != nil || detail.Items != 50 || len(detail.ItemIDs) != 50 || !detail.HasFallback {
		t.Fatalf("pool after 1000 anonymous claims = %+v, %v", detail, err)
	}
}

func TestPoolConcurrentCapabilityClaimsNeverRepeat(t *testing.T) {
	s, _ := bigPool(t, Options{})
	pool := newPool(t, s, poolOwner)
	want := publishN(t, s, poolOwner, pool, 1000)
	secret := newCapability(t, s, poolOwner, QueueOptions{})

	var mu sync.Mutex
	seen := map[string]int{}
	var wg sync.WaitGroup
	for i := 0; i < 1000; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got, err := s.Claim(ClaimRequest{Pool: pool, Capability: secret, Client: "c"})
			if err != nil || got.Kind != ClaimSingleUse {
				t.Errorf("claim = %+v, %v", got, err)
				return
			}
			mu.Lock()
			seen[string(got.Item)]++
			mu.Unlock()
		}()
	}
	wg.Wait()
	if len(seen) != 1000 {
		t.Fatalf("distinct items = %d, want 1000", len(seen))
	}
	for item, n := range seen {
		if n != 1 || !want[item] {
			t.Fatalf("item %q served %d times (published=%v)", item, n, want[item])
		}
	}
	if _, err := s.Claim(ClaimRequest{Pool: pool, Capability: secret, Client: "c"}); !errors.Is(err, ErrPoolEmpty) {
		t.Fatalf("claim on the exhausted pool without a fallback = %v", err)
	}
}

func TestPoolTakeIsDurableAcrossReopen(t *testing.T) {
	dir := t.TempDir()
	clock := &testClock{t: time.Unix(1_800_000_000, 0)}
	opts := Options{Now: clock.Now, PoolClaimsPerMinute: 1000, PoolClaimsPerIPPerMinute: 1000}
	s, err := Open(dir, opts)
	if err != nil {
		t.Fatal(err)
	}
	pool := newPool(t, s, poolOwner)
	publishN(t, s, poolOwner, pool, 3)
	secret := newCapability(t, s, poolOwner, QueueOptions{})
	first, err := s.Claim(ClaimRequest{Pool: pool, Capability: secret, Client: "c"})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(dir, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	got := map[string]bool{string(first.Item): true}
	for i := 0; i < 2; i++ {
		c, err := s.Claim(ClaimRequest{Pool: pool, Capability: secret, Client: "c"})
		if err != nil || got[string(c.Item)] {
			t.Fatalf("after reopen: %+v, %v (already served: %v)", c, err, got)
		}
		got[string(c.Item)] = true
	}
	if _, err := s.Claim(ClaimRequest{Pool: pool, Capability: secret, Client: "c"}); !errors.Is(err, ErrPoolEmpty) {
		t.Fatalf("fourth claim = %v", err)
	}
}

func TestPoolExhaustedPoolReturnsFallbackAndKeepsIt(t *testing.T) {
	s, _ := bigPool(t, Options{})
	pool := newPool(t, s, poolOwner)
	publishN(t, s, poolOwner, pool, 2)
	secret := newCapability(t, s, poolOwner, QueueOptions{})
	if err := s.SetFallback(poolOwner, pool, []byte("reusable")); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if got, err := s.Claim(ClaimRequest{Pool: pool, Capability: secret, Client: "c"}); err != nil || got.Kind != ClaimSingleUse {
			t.Fatalf("claim %d = %+v, %v", i, got, err)
		}
	}
	for i := 0; i < 5; i++ {
		got, err := s.Claim(ClaimRequest{Pool: pool, Capability: secret, Client: "c"})
		if err != nil || got.Kind != ClaimFallback || string(got.Item) != "reusable" {
			t.Fatalf("exhausted claim %d = %+v, %v", i, got, err)
		}
	}
	if err := s.SetFallback(poolOwner, pool, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Claim(ClaimRequest{Pool: pool, Capability: secret, Client: "c"}); !errors.Is(err, ErrPoolEmpty) {
		t.Fatalf("claim after the fallback was cleared = %v", err)
	}
}

func TestPoolOnlyAnOwnersLiveCapabilityTakesSingleUse(t *testing.T) {
	s, clock := bigPool(t, Options{})
	pool := newPool(t, s, poolOwner)
	publishN(t, s, poolOwner, pool, 10)
	if err := s.SetFallback(poolOwner, pool, []byte("shared")); err != nil {
		t.Fatal(err)
	}
	other := newCapability(t, s, poolOwner2, QueueOptions{})
	revokedView, revoked, err := s.Create(poolOwner, QueueOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Revoke(poolOwner, revokedView.ID); err != nil {
		t.Fatal(err)
	}
	expiring := newCapability(t, s, poolOwner, QueueOptions{ExpiresAt: ptr(clock.Now().Unix() + 5)})
	suspendedView, suspended, err := s.Create(poolOwner, QueueOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SuspendBox(suspendedView.ID); err != nil {
		t.Fatal(err)
	}
	clock.Advance(10 * time.Second)
	for name, secret := range map[string]string{
		"none": "", "garbage": strings.Repeat("0", 64), "other owner's queue": other,
		"revoked": revoked, "expired": expiring, "suspended box": suspended,
	} {
		got, err := s.Claim(ClaimRequest{Pool: pool, Capability: secret, Client: "c"})
		if err != nil || got.Kind != ClaimFallback || string(got.Item) != "shared" {
			t.Fatalf("%s: %+v, %v", name, got, err)
		}
	}
	if detail, _ := s.PoolItems(poolOwner, pool); detail.Items != 10 {
		t.Fatalf("items left = %d, want 10", detail.Items)
	}
	live := newCapability(t, s, poolOwner, QueueOptions{})
	if got, err := s.Claim(ClaimRequest{Pool: pool, Capability: live, Client: "c"}); err != nil || got.Kind != ClaimSingleUse {
		t.Fatalf("live capability = %+v, %v", got, err)
	}
}

func TestPoolRefusalIsOneAnswerForUnknownMalformedAndSuspended(t *testing.T) {
	s, _ := bigPool(t, Options{})
	pool := newPool(t, s, poolOwner)
	publishN(t, s, poolOwner, pool, 1)
	if err := s.SuspendOwner(poolOwner); err != nil {
		t.Fatal(err)
	}
	secret := ""
	for _, id := range []string{pool, strings.Repeat("ab", IDBytes), "nope", strings.ToUpper(pool)} {
		if _, err := s.Claim(ClaimRequest{Pool: id, Capability: secret, Client: "c"}); err != ErrPoolRefused {
			t.Fatalf("claim on %q = %v, want ErrPoolRefused", id, err)
		}
	}
	if _, err := s.PublishItems(poolOwner, pool, [][]byte{[]byte("x")}); !errors.Is(err, ErrOwnerSuspended) {
		t.Fatalf("publish while suspended = %v", err)
	}
	if _, err := s.CreatePool(poolOwner); !errors.Is(err, ErrOwnerSuspended) {
		t.Fatalf("create while suspended = %v", err)
	}
	if err := s.SetFallback(poolOwner, pool, []byte("x")); !errors.Is(err, ErrOwnerSuspended) {
		t.Fatalf("set fallback while suspended = %v", err)
	}
	if err := s.ResumeOwner(poolOwner); err != nil {
		t.Fatal(err)
	}
	if _, err := s.PublishItems(poolOwner, pool, [][]byte{[]byte("x")}); err != nil {
		t.Fatalf("publish after resume = %v", err)
	}
}

func TestPoolOwnerOnly(t *testing.T) {
	s, _ := bigPool(t, Options{})
	pool := newPool(t, s, poolOwner)
	ids, err := s.PublishItems(poolOwner, pool, [][]byte{[]byte("a"), []byte("b")})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.PublishItems(poolOwner2, pool, [][]byte{[]byte("x")}); !errors.Is(err, ErrPoolNotFound) {
		t.Fatalf("foreign publish = %v", err)
	}
	if _, err := s.PoolItems(poolOwner2, pool); !errors.Is(err, ErrPoolNotFound) {
		t.Fatalf("foreign list = %v", err)
	}
	if err := s.DeleteItem(poolOwner2, pool, ids[0]); !errors.Is(err, ErrPoolNotFound) {
		t.Fatalf("foreign delete item = %v", err)
	}
	if err := s.SetFallback(poolOwner2, pool, []byte("x")); !errors.Is(err, ErrPoolNotFound) {
		t.Fatalf("foreign fallback = %v", err)
	}
	if err := s.DeletePool(poolOwner2, pool); !errors.Is(err, ErrPoolNotFound) {
		t.Fatalf("foreign delete pool = %v", err)
	}
	if pools, _ := s.ListPools(poolOwner2); len(pools) != 0 {
		t.Fatalf("foreign pool list = %v", pools)
	}
	if detail, err := s.PoolItems(poolOwner, pool); err != nil || detail.Items != 2 {
		t.Fatalf("owner's pool = %+v, %v", detail, err)
	}
	if err := s.DeleteItem(poolOwner, pool, ids[0]); err != nil {
		t.Fatal(err)
	}
	if err := s.DeletePool(poolOwner, pool); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Claim(ClaimRequest{Pool: pool, Client: "c"}); err != ErrPoolRefused {
		t.Fatalf("claim on a deleted pool = %v", err)
	}
	if n, _ := s.countItems(pool); n != 0 {
		t.Fatalf("deleted pool still holds %d items", n)
	}
}

// The client key a claim carries reaches the limiter only: nothing in the
// database, keys or values, holds it.
