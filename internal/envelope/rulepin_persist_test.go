package envelope

import (
	"fmt"
	"testing"
	"time"
)

// expirePin moves a stored pin's expiry into the past, as a lapse would.
func expirePin(t *testing.T, s *Store, topic string) {
	t.Helper()
	s.pinMu.Lock()
	defer s.pinMu.Unlock()
	pin, err := s.readRulePin(topic)
	if err != nil || pin == nil {
		t.Fatalf("no pin for %q: %v", topic, err)
	}
	pin.ExpiresAtMs = time.Now().UnixMilli() - 1000
	if err := s.putRulePinLocked(pin); err != nil {
		t.Fatal(err)
	}
}

func storedPin(t *testing.T, s *Store, topic string) *RulePin {
	t.Helper()
	pin, err := s.readRulePin(topic)
	if err != nil {
		t.Fatal(err)
	}
	return pin
}

// B-1: a claim made only with ephemeral envelopes survives a restart, so an
// anonymous durable envelope cannot take the topic afterwards.
func TestEphemeralClaimSurvivesRestartAndDurableTakeoverFails(t *testing.T) {
	path := t.TempDir()
	s, err := NewStore(path, 3600, 65536)
	if err != nil {
		t.Fatal(err)
	}
	a, aPub := pinKey(t)
	b, bPub := pinKey(t)
	now := time.Now().Unix()
	mustPost(t, s, a, "app:r", "a", now, false, tokenRule(aPub))
	s.Close()
	s, err = NewStore(path, 3600, 65536)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if got := s.TopicRule("app:r"); got == nil || got.AuthPubkey != aPub {
		t.Fatalf("the claim did not survive the restart: %+v", got)
	}
	mustPost(t, s, b, "app:r", "b", now+1, true, tokenRule(bPub))
	if got := s.TopicRule("app:r"); got == nil || got.AuthPubkey != aPub {
		t.Fatalf("an anonymous durable envelope took the topic: %+v", got)
	}
	if pin := storedPin(t, s, "app:r"); pin.Signer != aPub || pin.ExpiresAtMs == 0 {
		t.Fatalf("stored pin = %+v", pin)
	}
}

// P10: the holder's older or timestamp-0 envelopes keep the pin alive, and
// never change the rule.
func TestKeepAliveFromAnyLiveEnvelopeOfTheHolder(t *testing.T) {
	s := pinTestStore(t)
	a, aPub := pinKey(t)
	b, bPub := pinKey(t)
	now := time.Now().Unix()
	if err := pinPost(t, s, a, "app:k", "1", now, false, false, payRule(4)); err != nil {
		t.Fatal(err)
	}
	first := storedPin(t, s, "app:k").ExpiresAtMs
	time.Sleep(20 * time.Millisecond)
	// Older, and timestamp 0, each with a rule that must not apply.
	if err := pinPost(t, s, a, "app:k", "old", now-500, false, false, payRule(7)); err != nil {
		t.Fatal(err)
	}
	second := storedPin(t, s, "app:k").ExpiresAtMs
	time.Sleep(20 * time.Millisecond)
	if err := pinPost(t, s, a, "app:k", "zero", 0, false, false, payRule(8)); err != nil {
		t.Fatal(err)
	}
	third := storedPin(t, s, "app:k").ExpiresAtMs
	if !(second > first && third > second) {
		t.Fatalf("expiry did not extend: %d %d %d", first, second, third)
	}
	if got := s.TopicRule("app:k"); got == nil || got.PriceSats != 4 {
		t.Fatalf("a keep-alive changed the rule: %+v", got)
	}
	// The lapse case end to end: the pin outlives its first envelope.
	_ = aPub
	if err := pinPost(t, s, b, "app:k", "b", now, true, false, tokenRule(bPub)); err != nil {
		t.Fatal(err)
	}
	if got := s.TopicRule("app:k"); got == nil || got.PriceSats != 4 {
		t.Fatalf("B took a kept-alive topic: %+v", got)
	}
}

func TestKeepAliveHoldsAfterTheFirstEnvelopeLapses(t *testing.T) {
	s := pinTestStore(t)
	a, _ := pinKey(t)
	b, bPub := pinKey(t)
	now := time.Now().Unix()
	postTTL(t, s, a, "app:l", "1", 1, payRule(4))
	if err := pinPost(t, s, a, "app:l", "older", now-500, false, false, nil); err != nil { // live and older
		t.Fatal(err)
	}
	time.Sleep(1200 * time.Millisecond)
	mustPost(t, s, b, "app:l", "b", now+1, true, tokenRule(bPub))
	if got := s.TopicRule("app:l"); got == nil || got.PriceSats != 4 {
		t.Fatalf("the holder lost its claim while still posting: %+v", got)
	}
}

// A lapsed pin is gone: the topic is unclaimed and the next claimer forms anew.
func TestExpiredPinIsUnclaimedAndANewClaimerForms(t *testing.T) {
	s := pinTestStore(t)
	a, aPub := pinKey(t)
	b, bPub := pinKey(t)
	now := time.Now().Unix()
	mustPost(t, s, a, "app:e", "a", now, false, tokenRule(aPub))
	expirePin(t, s, "app:e")
	if s.TopicRule("app:e") != nil || s.TopicRuleSetter("app:e") != "" {
		t.Fatal("an expired pin still resolves")
	}
	mustPost(t, s, b, "app:e", "b", now+1, true, tokenRule(bPub))
	if got := s.TopicRule("app:e"); got == nil || got.AuthPubkey != bPub {
		t.Fatalf("the new claimer did not form a pin: %+v", got)
	}
	if pin := storedPin(t, s, "app:e"); pin.ExpiresAtMs != 0 || pin.Signer != bPub {
		t.Fatalf("stored pin = %+v", pin)
	}
}

// Risk 3: the operator names A, then A's ephemeral rule envelopes apply.
func TestOperatorPinTakesTheSignersEphemeralRule(t *testing.T) {
	s := pinTestStore(t)
	a, aPub := pinKey(t)
	b, bPub := pinKey(t)
	now := time.Now().Unix()
	if _, err := s.SetTopicRuleSigner("app:o", aPub); err != nil {
		t.Fatal(err)
	}
	mustPost(t, s, b, "app:o", "b", now, false, tokenRule(bPub))
	if s.TopicRule("app:o") != nil {
		t.Fatal("a non-signer set a rule under an operator pin")
	}
	mustPost(t, s, a, "app:o", "a", now, false, payRule(6))
	if got := s.TopicRule("app:o"); got == nil || got.PriceSats != 6 {
		t.Fatalf("the operator's signer cannot set its rule: %+v", got)
	}
	if pin := storedPin(t, s, "app:o"); pin.Source != RuleSourceOperator || pin.ExpiresAtMs != 0 {
		t.Fatalf("an ephemeral envelope changed the operator pin's source or expiry: %+v", pin)
	}
}

// Risk 1: a newer ephemeral rule replaces a durable one; an old durable
// replay keeps the pin alive and permanent but never rolls the rule back.
func TestHoldersNewerEphemeralRuleReplacesAndOldDurableReplayDoesNot(t *testing.T) {
	s := pinTestStore(t)
	a, _ := pinKey(t)
	now := time.Now().Unix()
	mustPost(t, s, a, "app:u", "d1", now-10, true, payRule(1))
	mustPost(t, s, a, "app:u", "e1", now, false, payRule(2))
	if got := s.TopicRule("app:u"); got == nil || got.PriceSats != 2 {
		t.Fatalf("newer ephemeral rule did not replace: %+v", got)
	}
	mustPost(t, s, a, "app:u", "d0", now-20, true, payRule(3))
	if got := s.TopicRule("app:u"); got == nil || got.PriceSats != 2 {
		t.Fatalf("an old durable replay rolled the rule back: %+v", got)
	}
	if pin := storedPin(t, s, "app:u"); pin.ExpiresAtMs != 0 {
		t.Fatalf("a durable envelope did not make the pin permanent: %+v", pin)
	}
}

// At the cap a new ephemeral claim forms no pin but the envelope is stored;
// a durable claim still pins.
func TestExpiringPinCap(t *testing.T) {
	s := pinTestStore(t)
	a, aPub := pinKey(t)
	now := time.Now().Unix()
	s.pinMu.Lock()
	s.pinCount = expiringPinCount{n: MaxExpiringPins, loaded: true}
	s.pinMu.Unlock()
	mustPost(t, s, a, "app:c", "a", now, false, tokenRule(aPub))
	if s.TopicRule("app:c") != nil {
		t.Fatal("a pin formed at the cap")
	}
	if envs, _ := s.QueryByTopic("app:c", 10); len(envs) != 1 {
		t.Fatalf("the envelope was not accepted at the cap: %d", len(envs))
	}
	mustPost(t, s, a, "app:c2", "a", now, true, tokenRule(aPub))
	if s.TopicRule("app:c2") == nil {
		t.Fatal("a durable claim was refused at the cap")
	}
}

// The count follows forms, expiry and the sweep, so the cap frees up.
func TestPinCountFollowsFormsAndSweep(t *testing.T) {
	s := pinTestStore(t)
	a, aPub := pinKey(t)
	now := time.Now().Unix()
	for i := 0; i < 3; i++ {
		mustPost(t, s, a, fmt.Sprintf("app:n%d", i), "a", now, false, tokenRule(aPub))
	}
	s.pinMu.Lock()
	n, _ := s.expiringCountLocked(time.Now().UnixMilli())
	s.pinMu.Unlock()
	if n != 3 {
		t.Fatalf("count = %d, want 3", n)
	}
	expirePin(t, s, "app:n0")
	expirePin(t, s, "app:n1")
	s.ExpireEphemeral()
	s.pinMu.Lock()
	n, _ = s.expiringCountLocked(time.Now().UnixMilli())
	s.pinMu.Unlock()
	if n != 1 {
		t.Fatalf("count after the sweep = %d, want 1", n)
	}
}

// Risk 9: the sweep deletes expired pin records.
func TestSweepDeletesExpiredPins(t *testing.T) {
	s := pinTestStore(t)
	a, aPub := pinKey(t)
	mustPost(t, s, a, "app:w", "a", time.Now().Unix(), false, tokenRule(aPub))
	mustPost(t, s, a, "app:keep", "a", time.Now().Unix(), true, tokenRule(aPub))
	expirePin(t, s, "app:w")
	if storedPin(t, s, "app:w") == nil {
		t.Fatal("record gone before the sweep")
	}
	s.ExpireEphemeral()
	if storedPin(t, s, "app:w") != nil {
		t.Fatal("the sweep left an expired pin record")
	}
	if storedPin(t, s, "app:keep") == nil {
		t.Fatal("the sweep removed a permanent pin")
	}
}

// Deleting an envelope no longer touches pins.
func TestDeletingAnEnvelopeLeavesThePin(t *testing.T) {
	s := pinTestStore(t)
	a, aPub := pinKey(t)
	mustPost(t, s, a, "app:del", "x", time.Now().Unix(), false, tokenRule(aPub))
	env := &Envelope{Type: "data", Topic: "app:del", Payload: "x", Pubkey: aPub}
	if _, err := s.Delete("app:del", env.Key()); err != nil {
		t.Fatal(err)
	}
	if s.TopicRule("app:del") == nil {
		t.Fatal("deleting the envelope dropped the pin")
	}
}

// Clear reports not found for an expired pin; list shows each topic once,
// sorted, with its expiry.
func TestClearExpiredAndListOrder(t *testing.T) {
	s := pinTestStore(t)
	a, aPub := pinKey(t)
	now := time.Now().Unix()
	for _, topic := range []string{"app:z", "app:b", "app:m"} {
		mustPost(t, s, a, topic, "a", now, false, tokenRule(aPub))
	}
	mustPost(t, s, a, "app:b", "again", now+1, false, payRule(2))
	expirePin(t, s, "app:m")
	pins, total, err := s.ListTopicRules()
	if err != nil || total != 2 || len(pins) != 2 || pins[0].Topic != "app:b" || pins[1].Topic != "app:z" {
		t.Fatalf("list = %+v total %d err %v", pins, total, err)
	}
	if pins[0].ExpiresAtMs == 0 {
		t.Fatal("list does not carry the expiry")
	}
	if ok, err := s.ClearTopicRule("app:m"); err != nil || ok {
		t.Fatalf("clearing an expired pin = %v, %v; want not found", ok, err)
	}
	if ok, err := s.ClearTopicRule("app:b"); err != nil || !ok {
		t.Fatalf("clearing a live pin = %v, %v", ok, err)
	}
}

// A record written without an expiry (the earlier format and the migration's)
// is permanent.
func TestRecordWithoutExpiryIsPermanent(t *testing.T) {
	s := pinTestStore(t)
	_, aPub := pinKey(t)
	legacy := `{"Topic":"app:old","Signer":"` + aPub + `","Monetization":{"model":"token","auth_pubkey":"` + aPub + `"},"Timestamp":5,"Source":"learned"}`
	if err := s.db.Put(rulePinKey("app:old"), []byte(legacy), nil); err != nil {
		t.Fatal(err)
	}
	s.ExpireEphemeral()
	if s.TopicRuleSetter("app:old") != aPub {
		t.Fatal("a record without an expiry did not stay live")
	}
}
