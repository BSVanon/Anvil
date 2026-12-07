package envelope

import (
	"errors"
	"testing"
	"time"
)

// An ephemeral rule-bearing envelope whose pin cannot be read or written is
// refused: not stored in memory, not stored at all.
func TestEphemeralRuleEnvelopeRefusedWhenPinCannotBeRead(t *testing.T) {
	s, err := NewStore(t.TempDir(), 3600, 65536)
	if err != nil {
		t.Fatal(err)
	}
	a, aPub := pinKey(t)
	if err := s.Close(); err != nil { // every pin read now fails
		t.Fatal(err)
	}
	err = pinPost(t, s, a, "app:fault", "x", time.Now().Unix(), false, false, tokenRule(aPub))
	if err == nil {
		t.Fatal("ephemeral rule-bearing envelope was accepted although its pin could not be read")
	}
	s.mu.RLock()
	stored := len(s.ephemeral)
	s.mu.RUnlock()
	if stored != 0 {
		t.Fatalf("%d ephemeral envelopes stored after the refusal", stored)
	}
}

// The durable path refuses the same way (a pin fault is an ingest error).
func TestDurableRuleEnvelopeRefusedWhenStoreFails(t *testing.T) {
	s, err := NewStore(t.TempDir(), 3600, 65536)
	if err != nil {
		t.Fatal(err)
	}
	a, aPub := pinKey(t)
	s.Close()
	if err := pinPost(t, s, a, "app:fault", "x", time.Now().Unix(), true, false, tokenRule(aPub)); err == nil {
		t.Fatal("durable rule-bearing envelope accepted on a failed store")
	}
}

// A pin read fault is an error from TopicRuleChecked, never "no rule".
func TestTopicRuleCheckedReportsAReadFault(t *testing.T) {
	s, err := NewStore(t.TempDir(), 3600, 65536)
	if err != nil {
		t.Fatal(err)
	}
	a, _ := pinKey(t)
	mustPost(t, s, a, "app:fault", "x", time.Now().Unix(), true, payRule(5))
	if mon, err := s.TopicRuleChecked("app:fault"); err != nil || mon == nil || mon.PriceSats != 5 {
		t.Fatalf("healthy read = %+v, %v", mon, err)
	}
	s.Close()
	if mon, err := s.TopicRuleChecked("app:fault"); err == nil || mon != nil {
		t.Fatalf("closed store read = %+v, %v; want an error", mon, err)
	}
}

// Setting an operator signer is one commit: a reader sees the old rule until
// the scan is done and the new pin is written, never a signer with no rule.
func TestSetSignerNeverShowsAnIntermediateNoRulePin(t *testing.T) {
	s := pinTestStore(t)
	a, _ := pinKey(t)
	b, bPub := pinKey(t)
	now := time.Now().Unix()
	mustPost(t, s, a, "app:handover", "a", now-10, true, payRule(5))
	mustPost(t, s, b, "app:handover", "b", now-5, true, payRule(9)) // stored, but A holds the pin
	if got := s.TopicRule("app:handover"); got == nil || got.PriceSats != 5 {
		t.Fatalf("setup: rule = %+v", got)
	}

	s.mu.Lock() // the scan's read lock now blocks, as a long scan would
	done := make(chan error, 1)
	go func() {
		_, err := s.SetTopicRuleSigner("app:handover", bPub)
		done <- err
	}()
	time.Sleep(150 * time.Millisecond)
	mid := s.TopicRule("app:handover")
	s.mu.Unlock()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if mid == nil || mid.PriceSats != 5 {
		t.Fatalf("a reader during the set saw %+v, want the old rule (price 5)", mid)
	}
	if got := s.TopicRule("app:handover"); got == nil || got.PriceSats != 9 {
		t.Fatalf("after the set the rule = %+v, want B's (price 9)", got)
	}
	if got := s.TopicRuleSetter("app:handover"); got != bPub {
		t.Fatalf("setter = %s, want B", got)
	}
}

// A scan error returns an error and leaves the old pin exactly as it was.
func TestSetSignerScanErrorWritesNothing(t *testing.T) {
	s := pinTestStore(t)
	a, aPub := pinKey(t)
	_, bPub := pinKey(t)
	mustPost(t, s, a, "app:handover", "a", time.Now().Unix()-10, true, payRule(5))
	before, _ := s.readRulePin("app:handover")

	boom := errors.New("scan failed")
	prev := scanPublicForSigner
	scanPublicForSigner = func(*Store, string, int, int64, func(*Envelope) bool) error { return boom }
	defer func() { scanPublicForSigner = prev }()

	if _, err := s.SetTopicRuleSigner("app:handover", bPub); err == nil {
		t.Fatal("a scan error was ignored")
	}
	after, _ := s.readRulePin("app:handover")
	if after == nil || before == nil || after.Signer != aPub || string(encodePin(after)) != string(encodePin(before)) {
		t.Fatalf("pin changed after a failed set: before %+v after %+v", before, after)
	}
	if _, err := s.ApplyDeclaredTopicRules(map[string]string{"app:handover": bPub}); err == nil {
		t.Fatal("boot apply swallowed the scan error")
	}
}

// A nil-rule operator pin (the signer had not posted) is rescanned at boot, so
// a signer that posted since is picked up.
func TestBootRescansANilRuleOperatorPin(t *testing.T) {
	s := pinTestStore(t)
	b, bPub := pinKey(t)
	if _, err := s.SetTopicRuleSigner("app:late", bPub); err != nil {
		t.Fatal(err)
	}
	if got := s.TopicRule("app:late"); got != nil {
		t.Fatalf("rule before the signer posted: %+v", got)
	}
	// Plant the older state directly: the signer's envelope is stored without
	// the pin having followed it.
	env := &Envelope{Type: "data", Topic: "app:late", Payload: "x", Timestamp: time.Now().Unix(), Durable: true, Monetization: payRule(3)}
	env.Sign(b)
	if err := s.writeDurable(env, mustMarshal(t, env), LocalOrigin()); err != nil {
		t.Fatal(err)
	}
	s.pinMu.Lock()
	_ = s.putRulePinLocked(&RulePin{Topic: "app:late", Signer: bPub, Source: RuleSourceOperator})
	s.pinMu.Unlock()
	if got := s.TopicRule("app:late"); got != nil {
		t.Fatalf("setup: rule = %+v", got)
	}
	if _, err := s.ApplyDeclaredTopicRules(map[string]string{"app:late": bPub}); err != nil {
		t.Fatal(err)
	}
	if got := s.TopicRule("app:late"); got == nil || got.PriceSats != 3 {
		t.Fatalf("boot did not rescan the nil-rule pin: %+v", got)
	}
}

func mustMarshal(t *testing.T, env *Envelope) []byte {
	t.Helper()
	data, err := env.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	return data
}
