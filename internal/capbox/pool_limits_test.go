package capbox

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestPoolQuotas(t *testing.T) {
	s, _ := bigPool(t, Options{PoolsPerOwner: 2, PoolMaxItems: 3, PoolMaxItemBytes: 4})
	first := newPool(t, s, poolOwner)
	newPool(t, s, poolOwner)
	if _, err := s.CreatePool(poolOwner); !errors.Is(err, ErrPoolLimit) {
		t.Fatalf("third pool = %v", err)
	}
	if _, err := s.CreatePool(poolOwner2); err != nil {
		t.Fatalf("another owner's pool = %v", err)
	}
	if _, err := s.PublishItems(poolOwner, first, [][]byte{[]byte("abcde")}); !errors.Is(err, ErrItemTooLarge) {
		t.Fatalf("oversize item = %v", err)
	}
	if _, err := s.PublishItems(poolOwner, first, [][]byte{[]byte("ok"), {}}); !errors.Is(err, ErrItemInvalid) {
		t.Fatalf("empty item = %v", err)
	}
	if _, err := s.PublishItems(poolOwner, first, nil); !errors.Is(err, ErrItemInvalid) {
		t.Fatalf("empty batch = %v", err)
	}
	if err := s.SetFallback(poolOwner, first, []byte("abcde")); !errors.Is(err, ErrItemTooLarge) {
		t.Fatalf("oversize fallback = %v", err)
	}
	if _, err := s.PublishItems(poolOwner, first, [][]byte{[]byte("a"), []byte("b")}); err != nil {
		t.Fatal(err)
	}
	// All or none: a batch that does not fit adds nothing.
	if _, err := s.PublishItems(poolOwner, first, [][]byte{[]byte("c"), []byte("d")}); !errors.Is(err, ErrPoolFull) {
		t.Fatalf("overfull batch = %v", err)
	}
	if detail, _ := s.PoolItems(poolOwner, first); detail.Items != 2 {
		t.Fatalf("items after a refused batch = %d, want 2", detail.Items)
	}
	if _, err := s.PublishItems(poolOwner, first, [][]byte{[]byte("c")}); err != nil {
		t.Fatalf("batch that fits exactly = %v", err)
	}
}

func TestPoolClaimRatePerPoolAndPerClient(t *testing.T) {
	s, clock := bigPool(t, Options{PoolClaimsPerMinute: 3, PoolClaimsPerIPPerMinute: 2})
	// The per-pool bucket first: two clients, so the per-client one holds.
	s.opts.PoolClaimsPerIPPerMinute = 1000
	pool := newPool(t, s, poolOwner)
	if err := s.SetFallback(poolOwner, pool, []byte("shared")); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		if _, err := s.Claim(ClaimRequest{Pool: pool, Client: fmt.Sprint("c", i)}); err != nil {
			t.Fatalf("claim %d = %v", i, err)
		}
	}
	if _, err := s.Claim(ClaimRequest{Pool: pool, Client: "c9"}); !errors.Is(err, ErrClaimLimited) {
		t.Fatalf("fourth claim on the pool = %v", err)
	}
	clock.Advance(time.Minute)
	if _, err := s.Claim(ClaimRequest{Pool: pool, Client: "c9"}); err != nil {
		t.Fatalf("claim after the pool bucket refilled = %v", err)
	}

	// The per-client bucket: one client over its rate is limited on every
	// pool, including one that does not exist, so it learns nothing.
	s.opts.PoolClaimsPerIPPerMinute = 2
	s.opts.PoolClaimsPerMinute = 1000
	pool = newPool(t, s, poolOwner)
	if err := s.SetFallback(poolOwner, pool, []byte("shared")); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if _, err := s.Claim(ClaimRequest{Pool: pool, Client: "busy"}); err != nil {
			t.Fatalf("busy claim %d = %v", i, err)
		}
	}
	if _, err := s.Claim(ClaimRequest{Pool: pool, Client: "busy"}); !errors.Is(err, ErrClaimLimited) {
		t.Fatalf("third claim by one client = %v", err)
	}
	if _, err := s.Claim(ClaimRequest{Pool: strings.Repeat("ab", IDBytes), Client: "busy"}); !errors.Is(err, ErrClaimLimited) {
		t.Fatalf("limited client on an unknown pool = %v", err)
	}
	if _, err := s.Claim(ClaimRequest{Pool: pool, Client: "fresh"}); err != nil {
		t.Fatalf("a different client = %v", err)
	}
}

func TestPoolItemsAreNeverParsed(t *testing.T) {
	s, _ := bigPool(t, Options{})
	pool := newPool(t, s, poolOwner)
	secret := newCapability(t, s, poolOwner, QueueOptions{})
	raw := []byte{0x00, 0xff, 0xfe, '{', '"', 0x80}
	if _, err := s.PublishItems(poolOwner, pool, [][]byte{raw}); err != nil {
		t.Fatal(err)
	}
	got, err := s.Claim(ClaimRequest{Pool: pool, Capability: secret, Client: "c"})
	if err != nil || !bytes.Equal(got.Item, raw) {
		t.Fatalf("claim = %q, %v", got.Item, err)
	}
}

func TestPoolStoresNothingAboutTheClaimant(t *testing.T) {
	s, _ := bigPool(t, Options{})
	pool := newPool(t, s, poolOwner)
	publishN(t, s, poolOwner, pool, 3)
	if err := s.SetFallback(poolOwner, pool, []byte("shared")); err != nil {
		t.Fatal(err)
	}
	secret := newCapability(t, s, poolOwner, QueueOptions{})
	marker := "client-key-marker-203.0.113.77"
	for _, capability := range []string{"", secret, strings.Repeat("0", 64)} {
		if _, err := s.Claim(ClaimRequest{Pool: pool, Capability: capability, Client: marker}); err != nil {
			t.Fatal(err)
		}
	}
	iter := s.db.NewIterator(nil, nil)
	defer iter.Release()
	for iter.Next() {
		if bytes.Contains(iter.Key(), []byte(marker)) || bytes.Contains(iter.Value(), []byte(marker)) {
			t.Fatalf("the database holds the client key under %q", iter.Key())
		}
		if bytes.Contains(iter.Key(), []byte(secret)) || bytes.Contains(iter.Value(), []byte(secret)) {
			t.Fatalf("the database holds the capability under %q", iter.Key())
		}
	}
}
