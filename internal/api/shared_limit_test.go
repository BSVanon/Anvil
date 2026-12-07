package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/BSVanon/Anvil/internal/clientkey"
)

func sharedRequest(factor int) *http.Request {
	r := httptest.NewRequest(http.MethodGet, "/x", nil)
	return clientkey.WithSharedLimitFactor(clientkey.WithoutClientAddress(r), factor)
}

func TestRequestLimitFactorOnlyAppliesToRequestsWithoutAClientAddress(t *testing.T) {
	plain := clientkey.WithSharedLimitFactor(httptest.NewRequest(http.MethodGet, "/x", nil), 10)
	if got := requestLimitFactor(plain); got != 1 {
		t.Fatalf("a request with a client address got factor %d, want 1", got)
	}
	if got := requestLimitFactor(sharedRequest(10)); got != 10 {
		t.Fatalf("a shared-key request got factor %d, want 10", got)
	}
	if got := requestLimitFactor(clientkey.WithoutClientAddress(httptest.NewRequest(http.MethodGet, "/x", nil))); got != 1 {
		t.Fatalf("a shared-key request with no factor got %d, want 1", got)
	}
}

func TestSpentRouteLimiterAppliesTheSharedLimitFactor(t *testing.T) {
	l := newSpentRouteLimiter(3, false, 1)
	allowed := func(r *http.Request, n int) int {
		got := 0
		for i := 0; i < n; i++ {
			if _, ok := l.allow(r); ok {
				got++
			}
		}
		return got
	}
	if got := allowed(sharedRequest(1), 10); got != 3 {
		t.Fatalf("one-client allowance admitted %d, want 3", got)
	}
	l = newSpentRouteLimiter(3, false, 1)
	if got := allowed(sharedRequest(4), 20); got != 12 {
		t.Fatalf("shared key with factor 4 admitted %d, want 12", got)
	}
}

func TestBRC121ShareAppliesTheSharedLimitFactor(t *testing.T) {
	s := newBRC121Shares()
	held := 0
	for i := 0; i < brc121ClientShare*3; i++ {
		release, ok := s.takeFactor(context.Background(), "shared", 3)
		if !ok {
			t.Fatalf("take %d with factor 3 refused, want %d held", i, brc121ClientShare*3)
		}
		defer release()
		held++
	}
	// The next take must wait, not hold: a cancelled context ends the wait.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if release, ok := s.takeFactor(ctx, "shared", 3); ok {
		release()
		t.Fatalf("a take beyond factor x share was granted (held %d)", held)
	}
	s2 := newBRC121Shares()
	for i := 0; i < brc121ClientShare; i++ {
		release, ok := s2.take(context.Background(), "one")
		if !ok {
			t.Fatalf("one-client take %d refused", i)
		}
		defer release()
	}
	if release, ok := s2.take(ctx, "one"); ok {
		release()
		t.Fatal("a one-client take beyond its share was granted")
	}
}

func TestBRC31WaitAdmissionAppliesTheSharedLimitFactor(t *testing.T) {
	a := newBRC31WaitAdmission(false, 1)
	var releases []func()
	t.Cleanup(func() {
		for _, release := range releases {
			release()
		}
	})
	for i := 0; i < brc31CertificateWaitsPerClient*2; i++ {
		release, ok := a.acquire(sharedRequest(2))
		if !ok {
			t.Fatalf("acquire %d with factor 2 refused, want %d admitted", i, brc31CertificateWaitsPerClient*2)
		}
		releases = append(releases, release)
	}
	if release, ok := a.acquire(sharedRequest(2)); ok {
		release()
		t.Fatal("an acquire beyond factor x per-client was admitted")
	}
}
