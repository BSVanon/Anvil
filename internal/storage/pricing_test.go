package storage

import (
	"math"
	"strings"
	"testing"
)

// The rate is satoshis per gigabyte (10^9 bytes) per 30-day month (43200
// minutes), the reference storage server's units, rounded up.
func TestRatePricerPricesBytesTimesRetention(t *testing.T) {
	p := RatePricer{PerGBMonth: 100000, Floor: 0}
	for _, tc := range []struct {
		size, minutes, want int64
	}{
		{1_000_000_000, 43200, 100000}, // one GB for one month
		{2_000_000_000, 43200, 200000}, // twice the bytes
		{1_000_000_000, 86400, 200000}, // twice the time
		{500_000_000, 43200, 50000},    // half a GB
		{1, 1, 1},                      // a fraction of a satoshi rounds up
		{1_000_000_000, 43201, 100003}, // 100002.3 rounds up
		{0, 43200, 0},                  // nothing stored costs nothing
	} {
		got, err := p.Price(tc.size, tc.minutes)
		if err != nil || got != tc.want {
			t.Errorf("Price(%d, %d) = %d, %v; want %d", tc.size, tc.minutes, got, err, tc.want)
		}
	}
}

// A paid file is never priced under the floor; a rate of 0 is the operator's
// subsidy and prices every file at 0, floor or not.
func TestRatePricerFloorAndSubsidy(t *testing.T) {
	floored := RatePricer{PerGBMonth: 100000, Floor: 250}
	if got, err := floored.Price(1, 60); err != nil || got != 250 {
		t.Fatalf("small file = %d, %v; want the floor 250", got, err)
	}
	if got, err := floored.Price(1_000_000_000, 43200); err != nil || got != 100000 {
		t.Fatalf("large file = %d, %v; want 100000", got, err)
	}
	subsidy := RatePricer{PerGBMonth: 0, Floor: 250}
	if got, err := subsidy.Price(1_000_000_000, 525600); err != nil || got != 0 {
		t.Fatalf("subsidized file = %d, %v; want 0", got, err)
	}
}

// Every size and retention the settings allow prices without overflow, and
// a price beyond int64 is refused rather than wrapped.
func TestRatePricerRefusesOverflow(t *testing.T) {
	p := RatePricer{PerGBMonth: 2_100_000_000_000_000, Floor: 1}
	if _, err := p.Price(1<<50, 10*365*24*60); err == nil {
		t.Fatal("overflowing price accepted")
	}
	if _, err := p.Price(-1, 60); err == nil {
		t.Fatal("negative size accepted")
	}
	if _, err := p.Price(1, -1); err == nil {
		t.Fatal("negative retention accepted")
	}
	if got, err := (RatePricer{PerGBMonth: 1}).Price(math.MaxInt64, 1); err != nil || got <= 0 {
		t.Fatalf("large size at a small rate = %d, %v", got, err)
	}
}

// The floor covers the advert transaction a paid file makes the node pay:
// its mining fee at the wallet's default rate plus the 1-satoshi output. It
// grows with the advert URL, which the advert output carries.
func TestAdvertFeeFloorCoversTheAdvertTransaction(t *testing.T) {
	short := AdvertFeeFloor("https://a.example")
	long := AdvertFeeFloor("https://a.example/" + strings.Repeat("a", 1000))
	if short <= 1 {
		t.Fatalf("floor = %d, want the fee plus the 1-satoshi output", short)
	}
	if long <= short {
		t.Fatalf("floor for a longer URL = %d, want above %d", long, short)
	}
	// At 100 sat/KB the renewal shape (funding inputs, the old advert input,
	// the advert output and a full set of change outputs) is about 2 KB.
	if short < 150 || short > 400 {
		t.Fatalf("floor = %d, want the estimate of about 200 satoshis", short)
	}
}
