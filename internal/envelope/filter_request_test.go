package envelope

import (
	"errors"
	"math"
	"strings"
	"testing"
	"time"
)

// NARROW 8: the filter request bound includes monetization fields and JSON
// expansion, and is checked before the request is encoded.
func TestFilterRequestBoundRefusesBeforeEncoding(t *testing.T) {
	key, _ := pinKey(t)
	signed := func(payload string, monetization *Monetization) *Envelope {
		env := &Envelope{Type: "data", Topic: "app:filter", Payload: payload, TTL: 60, Timestamp: time.Now().Unix(), Monetization: monetization}
		env.Sign(key)
		return env
	}
	for name, env := range map[string]*Envelope{
		"monetization fields": signed(strings.Repeat("p", 700<<10), &Monetization{
			Model: "passthrough", PriceSats: 1, PayeeLockingScriptHex: strings.Repeat("ab", 200<<10),
		}),
		"escaped payload": signed(strings.Repeat("<", 256<<10), nil),
	} {
		raw, err := env.Marshal()
		if err != nil || len(raw) <= FilterRequestLimit {
			t.Fatalf("%s: setup encodes to %d bytes", name, len(raw))
		}
		if got, err := env.MarshalForFilter(); err == nil || got != nil {
			t.Fatalf("%s: MarshalForFilter = %d bytes, %v; want a refusal before encoding", name, len(got), err)
		}
	}
	small := signed("fits", nil)
	if raw, err := small.MarshalForFilter(); err != nil || len(raw) == 0 {
		t.Fatalf("a small envelope was refused: %v", err)
	}
}

// The bound never undercounts the real encoding, including escapes, invalid
// UTF-8, line separators and the widest numbers.
func TestFilterRequestBoundCoversEncoding(t *testing.T) {
	samples := []string{"", "plain", "\"\\\n\r\t", "\x00\x01\x1f\b\f", "<>&", "  ", "\xff\xfe", "é漢\U0001F600", "�"}
	for _, a := range samples {
		for _, b := range samples {
			env := &Envelope{
				Version: math.MinInt64, Type: a, Topic: b, Payload: a + b, Signature: b, Pubkey: a,
				TTL: math.MinInt64, Durable: true, Timestamp: math.MinInt64, NoGossip: true, Private: true,
				Monetization: &Monetization{Model: a, PayeeLockingScriptHex: b, PriceSats: math.MinInt64, AuthPubkey: a + b},
			}
			raw, err := env.Marshal()
			if err != nil {
				t.Fatal(err)
			}
			if bound := env.FilterRequestBound(); bound < len(raw) {
				t.Fatalf("bound %d < encoded %d for %q / %q", bound, len(raw), a, b)
			}
		}
	}
}

// NARROW 10: the checked catch-up query reports an individual row or origin
// read failure instead of dropping the row.
func TestCheckedGossipQueryReportsRowAndOriginFaults(t *testing.T) {
	for _, stage := range []string{"row", "origin"} {
		s := pinTestStore(t)
		a, _ := pinKey(t)
		env := &Envelope{Type: "data", Topic: "app:checked", Payload: stage, Timestamp: time.Now().Unix(), Durable: true}
		env.Sign(a)
		if err := s.IngestFrom(env, OpenOrigin()); err != nil {
			t.Fatal(err)
		}
		SetGossipReadFaultForTest(stage, errors.New("injected read fault"))
		// The seam stands in for a fault in the checked reads only; the base
		// query keeps its unchecked reads.
		page, err := s.QueryGossipTopicPrefix("app:checked", 10, PageCursor{}, false, true)
		if err != nil || len(page) != 1 {
			t.Fatalf("%s: base query = %d rows, %v", stage, len(page), err)
		}
		if _, err := s.QueryGossipTopicPrefixChecked("app:checked", 10, PageCursor{}, false, true); err == nil {
			t.Fatalf("%s: checked query hid the read fault", stage)
		}
		if _, _, err := s.StoredOriginForChecked(env); err == nil {
			t.Fatalf("%s: checked origin hid the read fault", stage)
		}
		SetGossipReadFaultForTest(stage, nil)
		page, err = s.QueryGossipTopicPrefixChecked("app:checked", 10, PageCursor{}, false, true)
		if err != nil || len(page) != 1 {
			t.Fatalf("%s: checked query after recovery = %d rows, %v", stage, len(page), err)
		}
	}
}
