package envelope

import (
	"encoding/hex"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
)

func pinTestStore(t *testing.T) *Store {
	t.Helper()
	s, err := NewStore(t.TempDir(), 3600, 65536)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func pinKey(t *testing.T) (*ec.PrivateKey, string) {
	t.Helper()
	key, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	return key, hex.EncodeToString(key.PubKey().Compressed())
}

func tokenRule(auth string) *Monetization {
	return &Monetization{Model: MonetizationToken, AuthPubkey: auth}
}

func payRule(price int) *Monetization {
	return &Monetization{Model: MonetizationPassthrough, PayeeLockingScriptHex: "76a914" + fmt.Sprintf("%040x", price) + "88ac", PriceSats: price}
}

func pinPost(t *testing.T, s *Store, key *ec.PrivateKey, topic, payload string, ts int64, durable, private bool, mon *Monetization) error {
	t.Helper()
	env := &Envelope{Type: "data", Topic: topic, Payload: payload, Timestamp: ts, Durable: durable, Private: private, Monetization: mon}
	if !durable {
		env.TTL = 600
	}
	env.Sign(key)
	return s.Ingest(env)
}

func mustPost(t *testing.T, s *Store, key *ec.PrivateKey, topic, payload string, ts int64, durable bool, mon *Monetization) {
	t.Helper()
	if err := pinPost(t, s, key, topic, payload, ts, durable, false, mon); err != nil {
		t.Fatal(err)
	}
}

func TestFutureTimestampBound(t *testing.T) {
	s := pinTestStore(t)
	key, _ := pinKey(t)
	now := time.Now().Unix()
	if err := pinPost(t, s, key, "app:f", "far", now+3600, true, false, nil); !errors.Is(err, ErrFutureTimestamp) {
		t.Fatalf("far-future durable = %v, want ErrFutureTimestamp", err)
	}
	if err := pinPost(t, s, key, "app:f", "far", now+3600, false, false, nil); !errors.Is(err, ErrFutureTimestamp) {
		t.Fatalf("far-future ephemeral = %v, want ErrFutureTimestamp", err)
	}
	if err := pinPost(t, s, key, "app:f", "edge", now+590, true, false, nil); err != nil {
		t.Fatalf("inside the skew refused: %v", err)
	}
	if err := pinPost(t, s, key, "app:f", "legacy", 0, true, false, nil); err != nil {
		t.Fatalf("timestamp 0 refused: %v", err)
	}
	s.SetMaxFutureSkew(60)
	if err := pinPost(t, s, key, "app:f", "tight", now+120, true, false, nil); !errors.Is(err, ErrFutureTimestamp) {
		t.Fatalf("120s ahead with 60s skew = %v", err)
	}
	if got, _ := s.QueryExactTopic("app:f", 10); len(got) != 2 {
		t.Fatalf("stored %d envelopes, want only the two accepted", len(got))
	}
}

func TestFirstRuleBearingClaimerPinsAndOthersCannotReplace(t *testing.T) {
	for _, durable := range []bool{true, false} {
		t.Run(fmt.Sprintf("durable=%v", durable), func(t *testing.T) {
			s := pinTestStore(t)
			a, aPub := pinKey(t)
			b, _ := pinKey(t)
			now := time.Now().Unix()
			mustPost(t, s, a, "app:t", "a1", now-100, durable, tokenRule(aPub))
			// B posts newer, with its own rules: no change.
			mustPost(t, s, b, "app:t", "b1", now, durable, payRule(5))
			mustPost(t, s, b, "app:t", "b2", now+1, durable, tokenRule(aPub))
			if got := s.TopicRule("app:t"); got == nil || got.Model != MonetizationToken || got.AuthPubkey != aPub {
				t.Fatalf("rule after B's claims = %+v, want A's token rule", got)
			}
			// Backdated and free envelopes from B change nothing either.
			mustPost(t, s, b, "app:t", "b3", now-1000, durable, payRule(9))
			mustPost(t, s, b, "app:t", "b4", now+2, durable, nil)
			if got := s.TopicRule("app:t"); got == nil || got.Model != MonetizationToken {
				t.Fatalf("rule after B's backdated and free = %+v", got)
			}
		})
	}
}

func TestSameSignerUpdatesRuleByTimestamp(t *testing.T) {
	s := pinTestStore(t)
	a, aPub := pinKey(t)
	now := time.Now().Unix()
	mustPost(t, s, a, "app:u", "1", now-100, true, tokenRule(aPub))
	mustPost(t, s, a, "app:u", "2", now-50, true, payRule(7))
	if got := s.TopicRule("app:u"); got == nil || got.Model != MonetizationPassthrough || got.PriceSats != 7 {
		t.Fatalf("rule after same-signer update = %+v", got)
	}
	// An older timestamp from the same signer does not.
	mustPost(t, s, a, "app:u", "3", now-80, true, tokenRule(aPub))
	if got := s.TopicRule("app:u"); got == nil || got.Model != MonetizationPassthrough {
		t.Fatalf("older same-signer envelope changed the rule: %+v", got)
	}
	// Back to free: the topic has no rule, and A stays the rule-setter.
	mustPost(t, s, a, "app:u", "4", now-10, true, nil)
	if got := s.TopicRule("app:u"); got != nil {
		t.Fatalf("rule after free = %+v, want none", got)
	}
	b, _ := pinKey(t)
	mustPost(t, s, b, "app:u", "b", now, true, payRule(1))
	if got := s.TopicRule("app:u"); got != nil {
		t.Fatalf("B claimed a topic whose setter is A: %+v", got)
	}
	mustPost(t, s, a, "app:u", "5", now, true, payRule(3))
	if got := s.TopicRule("app:u"); got == nil || got.PriceSats != 3 {
		t.Fatalf("A could not set the rule again: %+v", got)
	}
}

func TestPrivateEnvelopeNeverPinsOrUpdates(t *testing.T) {
	s := pinTestStore(t)
	a, aPub := pinKey(t)
	now := time.Now().Unix()
	if err := pinPost(t, s, a, "app:p", "priv", now, true, true, tokenRule(aPub)); err != nil {
		t.Fatal(err)
	}
	if got := s.TopicRule("app:p"); got != nil {
		t.Fatalf("private envelope pinned a rule: %+v", got)
	}
	if pins, total, _ := s.ListTopicRules(); len(pins) != 0 || total != 0 {
		t.Fatalf("pins = %v total=%d", pins, total)
	}
	mustPost(t, s, a, "app:p", "pub", now, true, payRule(2))
	if err := pinPost(t, s, a, "app:p", "priv2", now+1, false, true, nil); err != nil {
		t.Fatal(err)
	}
	if got := s.TopicRule("app:p"); got == nil || got.PriceSats != 2 {
		t.Fatalf("private envelope updated the pin: %+v", got)
	}
}

func TestExactDuplicateChangesNothingAndHeartbeatNeverPins(t *testing.T) {
	s := pinTestStore(t)
	a, aPub := pinKey(t)
	now := time.Now().Unix()
	env := &Envelope{Type: "data", Topic: "app:d", Payload: "x", Timestamp: now, Durable: true, Monetization: tokenRule(aPub)}
	env.Sign(a)
	if err := s.Ingest(env); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ClearTopicRule("app:d"); err != nil {
		t.Fatal(err)
	}
	dup := *env
	if err := s.Ingest(&dup); err != nil {
		t.Fatal(err)
	}
	if got := s.TopicRule("app:d"); got != nil {
		t.Fatalf("an exact duplicate re-pinned the topic: %+v", got)
	}
	mustPost(t, s, a, rulePinHeartbeatTopic, "hb", now, false, tokenRule(aPub))
	if got := s.TopicRule(rulePinHeartbeatTopic); got != nil {
		t.Fatalf("heartbeat topic has a rule: %+v", got)
	}
}

func TestOperatorOverrideSetClearAndLearnedCannotReplace(t *testing.T) {
	s := pinTestStore(t)
	a, aPub := pinKey(t)
	b, bPub := pinKey(t)
	now := time.Now().Unix()
	mustPost(t, s, a, "app:o", "a", now-10, true, tokenRule(aPub))
	mustPost(t, s, b, "app:o", "b0", now-20, true, payRule(4))
	mustPost(t, s, b, "app:o", "b1", now-5, true, payRule(6))
	pin, err := s.SetTopicRuleSigner("app:o", bPub)
	if err != nil || pin.Source != RuleSourceOperator || pin.Signer != bPub {
		t.Fatalf("set = %+v, %v", pin, err)
	}
	if got := s.TopicRule("app:o"); got == nil || got.PriceSats != 6 {
		t.Fatalf("recorded rule = %+v, want B's newest stored public envelope", got)
	}
	mustPost(t, s, a, "app:o", "a2", now, true, tokenRule(aPub))
	if got := s.TopicRule("app:o"); got == nil || got.PriceSats != 6 {
		t.Fatalf("A replaced an operator pin: %+v", got)
	}
	mustPost(t, s, b, "app:o", "b2", now, true, payRule(8))
	if got := s.TopicRule("app:o"); got == nil || got.PriceSats != 8 {
		t.Fatalf("the operator's signer could not update: %+v", got)
	}
	// A signer with nothing stored leaves no rule until it posts.
	_, cPub := pinKey(t)
	if _, err := s.SetTopicRuleSigner("app:o", cPub); err != nil {
		t.Fatal(err)
	}
	if got := s.TopicRule("app:o"); got != nil {
		t.Fatalf("rule = %+v, want none until the signer posts", got)
	}
	if cleared, err := s.ClearTopicRule("app:o"); err != nil || !cleared {
		t.Fatalf("clear = %v, %v", cleared, err)
	}
	if cleared, _ := s.ClearTopicRule("app:o"); cleared {
		t.Fatal("second clear reported a pin")
	}
	mustPost(t, s, a, "app:o", "a3", now+1, true, tokenRule(aPub))
	if got := s.TopicRule("app:o"); got == nil || got.Model != MonetizationToken {
		t.Fatalf("next claimant after clear = %+v", got)
	}
}

func TestApplyDeclaredTopicRules(t *testing.T) {
	s := pinTestStore(t)
	a, aPub := pinKey(t)
	_, bPub := pinKey(t)
	now := time.Now().Unix()
	mustPost(t, s, a, "app:c", "a", now, true, tokenRule(aPub))
	n, err := s.ApplyDeclaredTopicRules(map[string]string{"app:c": bPub, "app:new": aPub})
	if err != nil || n != 2 {
		t.Fatalf("applied %d, %v", n, err)
	}
	pins, total, _ := s.ListTopicRules()
	if total != 2 || len(pins) != 2 || pins[0].Signer != bPub || pins[0].Source != RuleSourceOperator {
		t.Fatalf("pins = %+v", pins)
	}
	// A learned pin whose signer matches only takes the source and keeps its rule.
	s2 := pinTestStore(t)
	mustPost(t, s2, a, "app:c", "a", now, true, tokenRule(aPub))
	if n, err := s2.ApplyDeclaredTopicRules(map[string]string{"app:c": aPub}); err != nil || n != 1 {
		t.Fatalf("applied %d, %v", n, err)
	}
	if got := s2.TopicRule("app:c"); got == nil || got.Model != MonetizationToken {
		t.Fatalf("rule lost on declare: %+v", got)
	}
}

func TestConcurrentIngestKeepsOnePinPerTopic(t *testing.T) {
	s := pinTestStore(t)
	now := time.Now().Unix()
	keys := make([]*ec.PrivateKey, 16)
	pubs := make([]string, 16)
	for i := range keys {
		keys[i], pubs[i] = pinKey(t)
	}
	var wg sync.WaitGroup
	for i := range keys {
		for j := 0; j < 8; j++ {
			wg.Add(1)
			go func(i, j int) {
				defer wg.Done()
				durable := (i+j)%2 == 0
				if err := pinPost(t, s, keys[i], "app:race", fmt.Sprintf("%d-%d", i, j), now+int64(j), durable, false, tokenRule(pubs[i])); err != nil {
					t.Error(err)
				}
			}(i, j)
		}
	}
	wg.Wait()
	pin, err := s.readRulePin("app:race")
	if err != nil || pin == nil {
		t.Fatalf("pin = %+v, %v", pin, err)
	}
	if pin.Monetization == nil || pin.Monetization.AuthPubkey != pin.Signer {
		t.Fatalf("pin mixes signers: signer %s rule %+v", pin.Signer, pin.Monetization)
	}
	// Later claims by any other key change nothing.
	other, otherPub := pinKey(t)
	mustPost(t, s, other, "app:race", "late", now+5, true, tokenRule(otherPub))
	if got := s.TopicRule("app:race"); got == nil || got.AuthPubkey != pin.Signer {
		t.Fatalf("late claimant took the rule: %+v", got)
	}
}

func TestMigrationPinsHonestRuleDropsFutureAndRunsOnce(t *testing.T) {
	path := t.TempDir()
	s, err := NewStore(path, 3600, 65536)
	if err != nil {
		t.Fatal(err)
	}
	s.SetMaxFutureSkew(86400 * 3650) // lets the fixture hold pre-upgrade far-future records
	a, aPub := pinKey(t)
	b, bPub := pinKey(t)
	now := time.Now().Unix()
	mustPost(t, s, a, "app:honest", "a", now-100, true, tokenRule(aPub))
	mustPost(t, s, a, "app:takeover", "a", now-100, true, payRule(5))
	mustPost(t, s, b, "app:takeover", "b", now+86400*365, true, tokenRule(bPub))
	mustPost(t, s, a, "app:free", "a", now-100, true, payRule(5))
	mustPost(t, s, a, "app:free", "a2", now-50, true, nil)
	if err := pinPost(t, s, a, "app:priv", "p", now, true, true, tokenRule(aPub)); err != nil {
		t.Fatal(err)
	}
	// Return to the pre-upgrade state: no pins, no marker, plus a damaged record.
	pins, _, _ := s.ListTopicRules()
	for _, p := range pins {
		_, _ = s.ClearTopicRule(p.Topic)
	}
	_ = s.db.Put(append(append([]byte{}, prefixDurable...), []byte("app:damaged:zz")...), []byte("{not json"), nil)
	s.SetMaxFutureSkew(600)

	report, err := s.MigrateTopicRulePins(time.Now())
	if err != nil || !report.Ran {
		t.Fatalf("migration = %+v, %v", report, err)
	}
	if report.Unreadable != 1 || report.FutureIgnored != 1 || report.Pinned != 2 {
		t.Fatalf("report = %+v, want 1 unreadable, 1 future, 2 pinned", report)
	}
	if got := s.TopicRule("app:honest"); got == nil || got.Model != MonetizationToken {
		t.Fatalf("honest rule = %+v", got)
	}
	if got := s.TopicRule("app:takeover"); got == nil || got.Model != MonetizationPassthrough || got.PriceSats != 5 {
		t.Fatalf("takeover topic rule = %+v, want the newest non-future envelope's", got)
	}
	if got := s.TopicRule("app:free"); got != nil {
		t.Fatalf("free topic got a rule: %+v", got)
	}
	if got := s.TopicRule("app:priv"); got != nil {
		t.Fatalf("private topic got a rule: %+v", got)
	}
	if again, err := s.MigrateTopicRulePins(time.Now()); err != nil || again.Ran {
		t.Fatalf("second run = %+v, %v; want none", again, err)
	}
}
