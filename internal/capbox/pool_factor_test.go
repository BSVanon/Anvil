package capbox

import (
	"errors"
	"testing"
)

// A shared key (requests that carry no client address) stands for Factor
// ordinary clients, so its per-client claim rate is Factor times one client's.
func TestPoolClaimFactorScalesThePerClientRate(t *testing.T) {
	s, _ := bigPool(t, Options{PoolClaimsPerIPPerMinute: 2})
	pool := newPool(t, s, poolOwner)
	if err := s.SetFallback(poolOwner, pool, []byte("shared")); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 6; i++ {
		if _, err := s.Claim(ClaimRequest{Pool: pool, Client: "shared", Factor: 3}); err != nil {
			t.Fatalf("shared-key claim %d with factor 3 = %v, want within 3 x 2", i, err)
		}
	}
	if _, err := s.Claim(ClaimRequest{Pool: pool, Client: "shared", Factor: 3}); !errors.Is(err, ErrClaimLimited) {
		t.Fatalf("seventh claim = %v, want ErrClaimLimited", err)
	}
	// An unset factor is one client's allowance.
	for i := 0; i < 2; i++ {
		if _, err := s.Claim(ClaimRequest{Pool: pool, Client: "single"}); err != nil {
			t.Fatalf("single claim %d = %v", i, err)
		}
	}
	if _, err := s.Claim(ClaimRequest{Pool: pool, Client: "single"}); !errors.Is(err, ErrClaimLimited) {
		t.Fatalf("third single claim = %v, want ErrClaimLimited", err)
	}
}
