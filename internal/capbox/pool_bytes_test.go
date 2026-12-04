package capbox

import (
	"errors"
	"strings"
	"testing"
	"time"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
)

// actualPoolBytes sums the stored items and fallbacks of every pool the owner
// holds, to compare with the running totals.
func actualPoolBytes(t *testing.T, s *Store, owner string) int64 {
	t.Helper()
	ids, err := s.ownerPoolIDs(owner)
	if err != nil {
		t.Fatal(err)
	}
	var total int64
	for _, id := range ids {
		view, err := s.AdminPool(id)
		if err != nil {
			t.Fatal(err)
		}
		total += view.Bytes
	}
	return total
}

func requireSums(t *testing.T, s *Store, owner string, wantOwner, wantNode int64) {
	t.Helper()
	gotOwner, gotNode, err := s.PoolBytes(owner)
	if err != nil || gotOwner != wantOwner || gotNode != wantNode {
		t.Fatalf("totals = owner %d node %d (%v), want %d and %d", gotOwner, gotNode, err, wantOwner, wantNode)
	}
	if actual := actualPoolBytes(t, s, owner); actual != wantOwner {
		t.Fatalf("stored bytes = %d, the owner total says %d", actual, wantOwner)
	}
}

func TestPoolOwnerByteCapRefusesWholeAndTotalsFollowEveryChange(t *testing.T) {
	s, _ := bigPool(t, Options{PoolOwnerMaxBytes: 100})
	pool := newPool(t, s, poolOwner)
	other := newPool(t, s, poolOwner)
	ids, err := s.PublishItems(poolOwner, pool, [][]byte{[]byte(strings.Repeat("a", 40)), []byte(strings.Repeat("b", 40))})
	if err != nil {
		t.Fatal(err)
	}
	requireSums(t, s, poolOwner, 80, 80)
	// Over the owner cap, whatever the pool: refused whole, nothing added.
	if _, err := s.PublishItems(poolOwner, other, [][]byte{[]byte("x"), []byte(strings.Repeat("c", 20))}); !errors.Is(err, ErrPoolFull) {
		t.Fatalf("publish over the owner cap = %v", err)
	}
	requireSums(t, s, poolOwner, 80, 80)
	if detail, _ := s.PoolItems(poolOwner, other); detail.Items != 0 {
		t.Fatalf("refused batch left %d items", detail.Items)
	}
	if err := s.SetFallback(poolOwner, other, []byte(strings.Repeat("f", 30))); !errors.Is(err, ErrPoolFull) {
		t.Fatalf("fallback over the owner cap = %v", err)
	}
	// A fallback that fits counts; replacing it counts only the difference.
	if err := s.SetFallback(poolOwner, other, []byte(strings.Repeat("f", 20))); err != nil {
		t.Fatal(err)
	}
	requireSums(t, s, poolOwner, 100, 100)
	if err := s.SetFallback(poolOwner, other, []byte(strings.Repeat("g", 5))); err != nil {
		t.Fatal(err)
	}
	requireSums(t, s, poolOwner, 85, 85)
	// A take frees its bytes.
	secret := newCapability(t, s, poolOwner, QueueOptions{})
	got, err := s.Claim(ClaimRequest{Pool: pool, Capability: secret, Client: "c"})
	if err != nil || got.Kind != ClaimSingleUse {
		t.Fatalf("take = %+v, %v", got, err)
	}
	requireSums(t, s, poolOwner, 45, 45)
	// An item delete, a fallback clear and a pool delete free theirs.
	if err := s.DeleteItem(poolOwner, pool, ids[0]); err != nil && !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	if err := s.SetFallback(poolOwner, other, nil); err != nil {
		t.Fatal(err)
	}
	if err := s.DeletePool(poolOwner, pool); err != nil {
		t.Fatal(err)
	}
	requireSums(t, s, poolOwner, 0, 0)
}

func TestPoolNodeByteCapIsSharedAndHasItsOwnError(t *testing.T) {
	s, _ := bigPool(t, Options{PoolOwnerMaxBytes: 1000, PoolMaxStoreBytes: 100})
	a := newPool(t, s, poolOwner)
	b := newPool(t, s, poolOwner2)
	if _, err := s.PublishItems(poolOwner, a, [][]byte{[]byte(strings.Repeat("a", 70))}); err != nil {
		t.Fatal(err)
	}
	// The second owner is far under its own cap but the node is not.
	if _, err := s.PublishItems(poolOwner2, b, [][]byte{[]byte(strings.Repeat("b", 40))}); !errors.Is(err, ErrPoolStoreFull) {
		t.Fatalf("publish over the node cap = %v", err)
	}
	if err := s.SetFallback(poolOwner2, b, []byte(strings.Repeat("b", 40))); !errors.Is(err, ErrPoolStoreFull) {
		t.Fatalf("fallback over the node cap = %v", err)
	}
	requireSums(t, s, poolOwner2, 0, 70)
	if _, err := s.PublishItems(poolOwner2, b, [][]byte{[]byte(strings.Repeat("b", 30))}); err != nil {
		t.Fatalf("publish that fits the node cap exactly = %v", err)
	}
	requireSums(t, s, poolOwner2, 30, 100)
	// The owner cap is reported first when both are passed.
	if _, err := s.PublishItems(poolOwner, a, [][]byte{[]byte("z")}); !errors.Is(err, ErrPoolStoreFull) {
		t.Fatalf("publish at a full node = %v", err)
	}
}

func TestPoolLoweredCapRefusesNewBytesAndKeepsStoredItems(t *testing.T) {
	s, _ := bigPool(t, Options{})
	pool := newPool(t, s, poolOwner)
	publishN(t, s, poolOwner, pool, 5)
	if err := s.SetFallback(poolOwner, pool, []byte("fallback")); err != nil {
		t.Fatal(err)
	}
	s.opts.PoolOwnerMaxBytes = 10
	s.opts.PoolMaxStoreBytes = 10
	if _, err := s.PublishItems(poolOwner, pool, [][]byte{[]byte("n")}); !errors.Is(err, ErrPoolFull) {
		t.Fatalf("publish after the cap was lowered = %v", err)
	}
	if detail, err := s.PoolItems(poolOwner, pool); err != nil || detail.Items != 5 {
		t.Fatalf("stored items = %+v, %v", detail, err)
	}
	secret := newCapability(t, s, poolOwner, QueueOptions{})
	if got, err := s.Claim(ClaimRequest{Pool: pool, Capability: secret, Client: "c"}); err != nil || got.Kind != ClaimSingleUse {
		t.Fatalf("claim after the cap was lowered = %+v, %v", got, err)
	}
}

// The take reaches the store through the synced write path.
func TestPoolTakeUsesSyncedWriteOptions(t *testing.T) {
	s, _ := bigPool(t, Options{})
	pool := newPool(t, s, poolOwner)
	publishN(t, s, poolOwner, pool, 2)
	secret := newCapability(t, s, poolOwner, QueueOptions{})
	var writes []bool
	s.pools.writeHook = func(sync bool) { writes = append(writes, sync) }
	if _, err := s.Claim(ClaimRequest{Pool: pool, Capability: secret, Client: "c"}); err != nil {
		t.Fatal(err)
	}
	if len(writes) != 1 || !writes[0] {
		t.Fatalf("writes during a take = %v, want one synced write", writes)
	}
	writes = nil
	if err := s.SetFallback(poolOwner, pool, []byte("f")); err != nil {
		t.Fatal(err)
	}
	if len(writes) != 1 || writes[0] {
		t.Fatalf("writes during a fallback change = %v, want one unsynced write", writes)
	}
}

func TestPoolSecureFirstUseQueuesDoNotQualifyForSingleUse(t *testing.T) {
	h := newHarness(t, Options{PoolClaimsPerMinute: 1_000_000, PoolClaimsPerIPPerMinute: 1_000_000})
	s := h.store
	pool := newPool(t, s, poolOwner)
	publishN(t, s, poolOwner, pool, 3)
	if err := s.SetFallback(poolOwner, pool, []byte("shared")); err != nil {
		t.Fatal(err)
	}
	_, unbound, err := s.Create(poolOwner, QueueOptions{SecureFirstUse: ptr(true)})
	if err != nil {
		t.Fatal(err)
	}
	// Not yet bound: the bare secret is the same as no capability.
	for _, capability := range []string{unbound, ""} {
		got, err := s.Claim(ClaimRequest{Pool: pool, Capability: capability, Client: "c"})
		if err != nil || got.Kind != ClaimFallback || string(got.Item) != "shared" {
			t.Fatalf("claim with %q = %+v, %v", capability, got, err)
		}
	}
	// Bound by a first signed send: still no single-use item.
	view, secret := h.create(t, poolOwner, QueueOptions{SecureFirstUse: ptr(true)})
	key, _ := ec.NewPrivateKey()
	if _, err := s.Send(signedSend(t, key, view.ID, secret, "hello", h.clock.Now())); err != nil {
		t.Fatal(err)
	}
	if rec, _, _ := s.getRecord(view.ID); rec == nil || rec.BoundKeyHash == "" {
		t.Fatalf("the queue did not bind: %+v", rec)
	}
	got, err := s.Claim(ClaimRequest{Pool: pool, Capability: secret, Client: "c"})
	if err != nil || got.Kind != ClaimFallback {
		t.Fatalf("claim with a bound queue's secret = %+v, %v", got, err)
	}
	if detail, _ := s.PoolItems(poolOwner, pool); detail.Items != 3 {
		t.Fatalf("items left = %d, want 3", detail.Items)
	}
	// An ordinary capability queue still takes one.
	plain := newCapability(t, s, poolOwner, QueueOptions{})
	if got, err := s.Claim(ClaimRequest{Pool: pool, Capability: plain, Client: "c"}); err != nil || got.Kind != ClaimSingleUse {
		t.Fatalf("claim with a capability queue = %+v, %v", got, err)
	}
}

func TestPoolSuspendByPoolRefusesLikeAnUnknownPool(t *testing.T) {
	s, _ := bigPool(t, Options{})
	pool := newPool(t, s, poolOwner)
	spare := newPool(t, s, poolOwner)
	publishN(t, s, poolOwner, pool, 2)
	if err := s.SetFallback(poolOwner, pool, []byte("abc")); err != nil {
		t.Fatal(err)
	}
	info, err := s.AdminPool(pool)
	if err != nil || info.Owner != poolOwner || info.Items != 2 || info.Bytes != 2*int64(len("item-00000"))+3 || !info.HasFallback || info.Suspended {
		t.Fatalf("pool info = %+v, %v", info, err)
	}
	if err := s.SuspendPool(pool); err != nil {
		t.Fatal(err)
	}
	unknown, unknownErr := s.Claim(ClaimRequest{Pool: strings.Repeat("ab", IDBytes), Client: "c"})
	got, gotErr := s.Claim(ClaimRequest{Pool: pool, Client: "c"})
	if !errors.Is(gotErr, ErrPoolRefused) || !errors.Is(unknownErr, ErrPoolRefused) || got.Item != nil || unknown.Item != nil {
		t.Fatalf("suspended = %+v, %v; unknown = %+v, %v", got, gotErr, unknown, unknownErr)
	}
	if _, err := s.PublishItems(poolOwner, pool, [][]byte{[]byte("n")}); !errors.Is(err, ErrPoolNotFound) {
		t.Fatalf("publish to a suspended pool = %v", err)
	}
	if err := s.SetFallback(poolOwner, pool, []byte("n")); !errors.Is(err, ErrPoolNotFound) {
		t.Fatalf("fallback on a suspended pool = %v", err)
	}
	// Only that pool: a sibling still serves, and the owner can still clear.
	if _, err := s.PublishItems(poolOwner, spare, [][]byte{[]byte("n")}); err != nil {
		t.Fatalf("publish to the sibling = %v", err)
	}
	if err := s.SetFallback(poolOwner, pool, nil); err != nil {
		t.Fatalf("clear on a suspended pool = %v", err)
	}
	if info, _ := s.AdminPool(pool); !info.Suspended {
		t.Fatalf("pool info = %+v", info)
	}
	if err := s.ResumePool(pool); err != nil {
		t.Fatal(err)
	}
	if _, err := s.PublishItems(poolOwner, pool, [][]byte{[]byte("n")}); err != nil {
		t.Fatalf("publish after resume = %v", err)
	}
	if err := s.SuspendPool(strings.Repeat("ab", IDBytes)); !errors.Is(err, ErrPoolNotFound) {
		t.Fatalf("suspend of an unknown pool = %v", err)
	}
	if _, err := s.AdminPool("not-an-id"); !errors.Is(err, ErrPoolNotFound) {
		t.Fatalf("info on a malformed id = %v", err)
	}
}

// An over-rate claim is refused before the owner's lock is taken, so a flood
// never waits on the queue sends that share the stripe.
func TestPoolOverRateClaimDoesNotTakeTheOwnerLock(t *testing.T) {
	s, _ := bigPool(t, Options{PoolClaimsPerMinute: 1})
	pool := newPool(t, s, poolOwner)
	if err := s.SetFallback(poolOwner, pool, []byte("f")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Claim(ClaimRequest{Pool: pool, Client: "c"}); err != nil {
		t.Fatal(err)
	}
	lock := s.ownerLock(poolOwner)
	lock.Lock()
	defer lock.Unlock()
	done := make(chan error, 1)
	go func() {
		_, err := s.Claim(ClaimRequest{Pool: pool, Client: "c"})
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, ErrClaimLimited) {
			t.Fatalf("over-rate claim = %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("an over-rate claim waited on the owner lock")
	}
}

func TestPoolClaimLimitedCarriesWholeSecondsAtLeastOne(t *testing.T) {
	s, clock := bigPool(t, Options{PoolClaimsPerMinute: 2})
	pool := newPool(t, s, poolOwner)
	if err := s.SetFallback(poolOwner, pool, []byte("f")); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if _, err := s.Claim(ClaimRequest{Pool: pool, Client: "c"}); err != nil {
			t.Fatal(err)
		}
	}
	var limited *ClaimLimitedError
	_, err := s.Claim(ClaimRequest{Pool: pool, Client: "c"})
	if !errors.As(err, &limited) || limited.RetryAfter != 30*time.Second {
		t.Fatalf("limited at 2/min = %v (%+v), want 30s", err, limited)
	}
	clock.Advance(29 * time.Second)
	if _, err := s.Claim(ClaimRequest{Pool: pool, Client: "c"}); !errors.As(err, &limited) || limited.RetryAfter != time.Second {
		t.Fatalf("limited a second before a token = %v (%+v), want 1s", err, limited)
	}
}
