package relay

import (
	"strconv"
	"testing"
	"time"
)

const allowanceTestID = "0123456789abcdef0123456789abcdef"

const allowanceTestDestination = "https://relay-target.example/q/" + allowanceTestID

func TestAdmitAllowanceKeysAndDoesNotPartiallySpend(t *testing.T) {
	now := time.Date(2026, time.December, 4, 0, 0, 0, 0, time.UTC)
	r := New(Options{
		Now: func() time.Time { return now }, FreePerAddressPerHour: 2,
		FreePerIdentityPerHour: 1, FreeNodePerHour: 10,
	})
	if _, _, ok := r.Admit("address-a", "identity-a", allowanceTestDestination); !ok {
		t.Fatal("first allowance refused")
	}
	if _, wait, ok := r.Admit("address-b", "identity-a", "https://other.example/q/"+allowanceTestID); ok || wait < time.Second {
		t.Fatalf("identity allowance = %v, %s", ok, wait)
	}
	// The rejected identity request must not consume address-b's slot.
	if _, _, ok := r.Admit("address-b", "identity-b", "https://third.example/q/"+allowanceTestID); !ok {
		t.Fatal("rejected allowance partially spent address-b")
	}
	if _, _, ok := r.Admit("address-a", "identity-c", "https://fourth.example/q/"+allowanceTestID); !ok {
		t.Fatal("second address allowance refused")
	}
	if _, wait, ok := r.Admit("address-a", "identity-d", "https://fifth.example/q/"+allowanceTestID); ok || wait < time.Second {
		t.Fatalf("address allowance = %v, %s", ok, wait)
	}
	now = now.Add(time.Hour)
	if _, _, ok := r.Admit("address-a", "identity-d", allowanceTestDestination); !ok {
		t.Fatal("hourly allowance did not free a slot")
	}
}

func TestAdmitNodeAllowanceAndPerHostLimit(t *testing.T) {
	now := time.Date(2026, time.December, 4, 0, 0, 0, 0, time.UTC)
	r := New(Options{
		Now: func() time.Time { return now }, FreePerAddressPerHour: 10,
		FreePerIdentityPerHour: 10, FreeNodePerHour: 2, PerHostPerMinute: 1,
	})
	for _, entry := range []struct{ address, identity string }{{"address-a", "identity-a"}, {"address-b", "identity-b"}} {
		if _, _, ok := r.Admit(entry.address, entry.identity, "https://"+entry.identity+".example/q/"+allowanceTestID); !ok {
			t.Fatalf("node allowance request for %s refused", entry.identity)
		}
	}
	if _, wait, ok := r.Admit("address-c", "identity-c", "https://node.example/q/"+allowanceTestID); ok || wait < time.Second {
		t.Fatalf("node allowance = %v, %s", ok, wait)
	}
	hosts := New(Options{Now: func() time.Time { return now }, PerHostPerMinute: 1})
	if _, _, ok := hosts.Admit("address-d", "identity-d", allowanceTestDestination); !ok {
		t.Fatal("first host request refused")
	}
	if code, wait, ok := hosts.Admit("address-e", "identity-e", "https://RELAY-TARGET.example/q/0123456789abcdef0123456789abcdef"); ok || code != "ERR_RELAY_HOST_BUSY" || wait < time.Second {
		t.Fatalf("case-insensitive host limit = %v, %s", ok, wait)
	}
	now = now.Add(time.Minute)
	if _, _, ok := hosts.Admit("address-e", "identity-e", allowanceTestDestination); !ok {
		t.Fatal("per-host slot did not free")
	}
}

func TestWindowCounterSweepsExpiredKeys(t *testing.T) {
	now := time.Date(2026, time.December, 4, 0, 0, 0, 0, time.UTC)
	counter := newWindowCounter(func() time.Time { return now }, time.Minute)
	for i := 0; i < 32; i++ {
		if ok, _ := counter.take("address-"+strconv.Itoa(i), 1); !ok {
			t.Fatalf("address %d refused", i)
		}
	}
	now = now.Add(time.Minute)
	if ok, _ := counter.take("new-address", 1); !ok {
		t.Fatal("new address refused")
	}
	if len(counter.buckets) != 1 {
		t.Fatalf("keys after sweep = %d, want 1", len(counter.buckets))
	}
}
