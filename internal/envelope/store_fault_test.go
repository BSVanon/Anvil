package envelope

import (
	"errors"
	"testing"
	"time"
)

// Every store fault on ingest wraps ErrStoreFault; the pin fault also matches
// ErrRulePinUnavailable; validation refusals match neither.
func TestIngestStoreFaultClassification(t *testing.T) {
	a, aPub := pinKey(t)
	now := time.Now().Unix()

	eph, _ := NewStore(t.TempDir(), 3600, 65536)
	eph.Close()
	err := pinPost(t, eph, a, "app:f", "x", now, false, false, tokenRule(aPub))
	if !errors.Is(err, ErrRulePinUnavailable) || !errors.Is(err, ErrStoreFault) {
		t.Fatalf("ephemeral rule envelope on a failed store: %v", err)
	}

	dur, _ := NewStore(t.TempDir(), 3600, 65536)
	dur.Close()
	err = pinPost(t, dur, a, "app:f", "x", now, true, false, nil) // fails at the initial lookup
	if !errors.Is(err, ErrStoreFault) || errors.Is(err, ErrRulePinUnavailable) {
		t.Fatalf("durable envelope on a failed store: %v", err)
	}

	ok := pinTestStore(t)
	if err := pinPost(t, ok, a, "app:f", "x", now+100000, true, false, nil); err == nil || errors.Is(err, ErrStoreFault) {
		t.Fatalf("future-dated refusal = %v, must not be a store fault", err)
	}
	if err := pinPost(t, ok, a, "app:f", "x", now, false, false, nil); err != nil {
		t.Fatal(err)
	}
	env := &Envelope{Type: "data", Topic: "app:f", Payload: "y", Timestamp: now, TTL: 600}
	env.Sign(a)
	env.Payload = "tampered"
	if err := ok.Ingest(env); err == nil || errors.Is(err, ErrStoreFault) {
		t.Fatalf("bad signature refusal = %v, must not be a store fault", err)
	}
	big := &Envelope{Type: "data", Topic: "app:f", Payload: "z", Timestamp: now, TTL: 99999999}
	big.Sign(a)
	if err := ok.Ingest(big); err == nil || errors.Is(err, ErrStoreFault) {
		t.Fatalf("TTL refusal = %v, must not be a store fault", err)
	}
}

// The durable rule-pin block is part of the write: with the envelope lookup
// healthy, a failing pin read is a pin fault (and a bypassed block would not
// call the step at all).
func TestDurablePinReadFaultRefusesRuleEnvelope(t *testing.T) {
	s, _ := NewStore(t.TempDir(), 3600, 65536)
	a, aPub := pinKey(t)
	var stages []string
	testDurablePinStep = func(stage string) {
		stages = append(stages, stage)
		if stage == "read" {
			s.db.Close() // the primary lookup already succeeded
		}
	}
	defer func() { testDurablePinStep = nil }()
	err := pinPost(t, s, a, "app:dur", "x", time.Now().Unix(), true, false, tokenRule(aPub))
	if len(stages) == 0 {
		t.Fatal("the durable rule-pin block was not reached")
	}
	if !errors.Is(err, ErrRulePinUnavailable) {
		t.Fatalf("durable pin read fault = %v, want ErrRulePinUnavailable", err)
	}
}

// A failure of the final atomic batch (after the pin was computed) is a store
// fault, and neither the envelope nor the pin is stored.
func TestDurableFinalBatchFaultIsStoreFault(t *testing.T) {
	dir := t.TempDir()
	s, _ := NewStore(dir, 3600, 65536)
	a, aPub := pinKey(t)
	var stages []string
	testDurablePinStep = func(stage string) {
		stages = append(stages, stage)
		if stage == "write" {
			s.db.Close()
		}
	}
	defer func() { testDurablePinStep = nil }()
	err := pinPost(t, s, a, "app:dur", "x", time.Now().Unix(), true, false, tokenRule(aPub))
	if len(stages) != 2 || stages[1] != "write" {
		t.Fatalf("stages = %v, want the pin block to run through its write step", stages)
	}
	if !errors.Is(err, ErrStoreFault) {
		t.Fatalf("final batch fault = %v, want ErrStoreFault", err)
	}
	testDurablePinStep = nil
	re, err := NewStore(dir, 3600, 65536)
	if err != nil {
		t.Fatal(err)
	}
	defer re.Close()
	if re.CountDurable() != 0 || re.TopicRule("app:dur") != nil || re.TopicRuleSetter("app:dur") != "" {
		t.Fatal("the refused envelope or its pin was stored")
	}
}

// A stored pin value that cannot be decoded is a fault for readers of the
// rule, and an operator can still set or clear it.
func TestUndecodablePinIsAFaultAndOperatorCanRepair(t *testing.T) {
	s := pinTestStore(t)
	_, aPub := pinKey(t)
	damage := func() {
		if err := s.db.Put(rulePinKey("app:bad"), []byte("{not json"), nil); err != nil {
			t.Fatal(err)
		}
	}
	damage()
	mon, err := s.TopicRuleChecked("app:bad")
	if mon != nil || !errors.Is(err, ErrRulePinUnavailable) {
		t.Fatalf("TopicRuleChecked on a damaged pin = %+v, %v", mon, err)
	}
	if s.TopicRule("app:bad") != nil || s.TopicRuleSetter("app:bad") != "" {
		t.Fatal("the legacy readers must report no rule for a damaged pin")
	}
	if _, err := s.SetTopicRuleSigner("app:bad", aPub); err != nil {
		t.Fatalf("operator set on a damaged pin: %v", err)
	}
	if _, err := s.TopicRuleChecked("app:bad"); err != nil {
		t.Fatalf("after the set: %v", err)
	}
	damage()
	if found, err := s.ClearTopicRule("app:bad"); err != nil || found {
		t.Fatalf("operator clear on a damaged pin = %v, %v", found, err)
	}
	if _, err := s.TopicRuleChecked("app:bad"); err != nil {
		t.Fatalf("after the clear: %v", err)
	}
}

// A different envelope from the chosen signer with the same timestamp, stored
// between the scan and the commit, replaces the scanned one.
func TestSetSignerEqualTimestampLateRuleReplacesScanned(t *testing.T) {
	s := pinTestStore(t)
	a, _ := pinKey(t)
	b, bPub := pinKey(t)
	now := time.Now().Unix() - 10
	mustPost(t, s, a, "app:eq", "a", now-5, true, payRule(5))
	mustPost(t, s, b, "app:eq", "b1", now, true, payRule(9)) // E1, stored while A holds the pin

	e2 := &Envelope{Type: "data", Topic: "app:eq", Payload: "b2", Timestamp: now, Durable: true, Monetization: payRule(11)}
	e2.Sign(b)
	calls := 0
	prev := scanPublicForSigner
	scanPublicForSigner = func(st *Store, topic string, n int, c int64, fn func(*Envelope) bool) error {
		calls++
		if calls == 1 {
			return prev(st, topic, n, c, fn)
		}
		fn(e2) // the second look finds E2, same timestamp as E1
		return nil
	}
	defer func() { scanPublicForSigner = prev }()
	pin, err := s.SetTopicRuleSigner("app:eq", bPub)
	if err != nil {
		t.Fatal(err)
	}
	if got := s.TopicRule("app:eq"); got == nil || got.PriceSats != 11 || pin.Monetization == nil || pin.Monetization.PriceSats != 11 {
		t.Fatalf("pin rule = %+v (returned %+v), want E2's 11 sats", got, pin.Monetization)
	}
	// The second look never moves the pin to an older rule.
	calls = 0
	scanPublicForSigner = func(st *Store, topic string, n int, c int64, fn func(*Envelope) bool) error {
		calls++
		if calls == 1 {
			return prev(st, topic, n, c, fn)
		}
		fn(&Envelope{Type: "data", Topic: "app:eq", Pubkey: bPub, Timestamp: now - 1, Monetization: payRule(1)})
		return nil
	}
	if _, err := s.SetTopicRuleSigner("app:eq", bPub); err != nil {
		t.Fatal(err)
	}
	if got := s.TopicRule("app:eq"); got == nil || got.PriceSats == 1 {
		t.Fatalf("the second look moved the pin to an older rule: %+v", got)
	}
}
