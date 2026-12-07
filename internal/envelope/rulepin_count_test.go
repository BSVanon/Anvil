package envelope

import (
	"bytes"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"
)

// pinCountAndDisk returns the cached expiring-pin count and the number of
// expiring records actually stored (lapsed ones included).
func pinCountAndDisk(s *Store) (cached, disk int) {
	s.pinMu.Lock()
	defer s.pinMu.Unlock()
	cached, _ = s.expiringCountLocked(time.Now().UnixMilli())
	disk, _ = s.countExpiringPins()
	return cached, disk
}

func requireCountMatchesDisk(t *testing.T, s *Store, want int) {
	t.Helper()
	cached, disk := pinCountAndDisk(s)
	if cached != disk || cached != want {
		t.Fatalf("cached count %d, stored expiring records %d, want %d", cached, disk, want)
	}
}

// Touching a lapsed record never moves the count: the record is still stored.
func TestTouchingLapsedPinLeavesCountUnchanged(t *testing.T) {
	s := pinTestStore(t)
	a, aPub := pinKey(t)
	b, bPub := pinKey(t)
	now := time.Now().Unix()
	mustPost(t, s, a, "app:l", "a", now, false, tokenRule(aPub))
	requireCountMatchesDisk(t, s, 1)
	expirePin(t, s, "app:l")
	for i := 0; i < 5; i++ {
		// A rule-less envelope from another signer touches the lapsed record.
		mustPost(t, s, b, "app:l", fmt.Sprintf("b%d", i), now+int64(i), false, nil)
		requireCountMatchesDisk(t, s, 1)
	}
	// A new claim over the lapsed record is net zero.
	mustPost(t, s, b, "app:l", "claim", now+10, false, tokenRule(bPub))
	requireCountMatchesDisk(t, s, 1)
	if got := s.TopicRuleSetter("app:l"); got != bPub {
		t.Fatalf("setter = %q", got)
	}
	// Overwriting a lapsed expiring record with a permanent one is -1.
	expirePin(t, s, "app:l")
	mustPost(t, s, a, "app:l", "durable", now+11, true, tokenRule(aPub))
	requireCountMatchesDisk(t, s, 0)
}

// Repeated touches of a lapsed record at the cap cannot open room under it.
func TestCapHoldsUnderRepeatedTouches(t *testing.T) {
	s := pinTestStore(t)
	a, aPub := pinKey(t)
	b, bPub := pinKey(t)
	now := time.Now().Unix()
	s.pinMu.Lock()
	s.pinCount = expiringPinCount{n: MaxExpiringPins - 1, loaded: true}
	s.pinMu.Unlock()
	mustPost(t, s, a, "app:x", "a", now, false, tokenRule(aPub))
	expirePin(t, s, "app:x")
	for i := 0; i < 20; i++ {
		mustPost(t, s, b, "app:x", fmt.Sprintf("t%d", i), now+int64(i), false, nil)
	}
	mustPost(t, s, b, "app:y", "y", now, false, tokenRule(bPub))
	if s.TopicRule("app:y") != nil {
		t.Fatal("a new claim formed a pin past the cap")
	}
	s.pinMu.Lock()
	n := s.pinCount.n
	s.pinMu.Unlock()
	if n != MaxExpiringPins {
		t.Fatalf("count = %d, want %d", n, MaxExpiringPins)
	}
	// The topic that already holds the lapsed record can still be re-claimed.
	mustPost(t, s, a, "app:x", "again", now+30, false, tokenRule(aPub))
	if s.TopicRule("app:x") == nil {
		t.Fatal("re-claiming the lapsed topic was refused at the cap")
	}
}

func TestOperatorReplaceAndClearAdjustCount(t *testing.T) {
	s := pinTestStore(t)
	a, aPub := pinKey(t)
	now := time.Now().Unix()
	mustPost(t, s, a, "app:r1", "a", now, false, tokenRule(aPub))
	mustPost(t, s, a, "app:r2", "a", now, false, tokenRule(aPub))
	mustPost(t, s, a, "app:r3", "a", now, false, tokenRule(aPub))
	requireCountMatchesDisk(t, s, 3)
	if _, err := s.SetTopicRuleSigner("app:r1", aPub); err != nil { // replace: expiring -> permanent
		t.Fatal(err)
	}
	requireCountMatchesDisk(t, s, 2)
	if ok, err := s.ClearTopicRule("app:r2"); err != nil || !ok { // clear a live expiring pin
		t.Fatalf("clear = %v, %v", ok, err)
	}
	requireCountMatchesDisk(t, s, 1)
	expirePin(t, s, "app:r3")
	mustPost(t, s, a, "app:r3", "touch", now+1, false, nil) // touch the lapsed record
	if ok, err := s.ClearTopicRule("app:r3"); err != nil || ok {
		t.Fatalf("clear of a lapsed record = %v, %v", ok, err)
	}
	requireCountMatchesDisk(t, s, 0)
	if ok, _ := s.ClearTopicRule("app:r1"); !ok { // clear a permanent pin: no change
		t.Fatal("permanent pin not cleared")
	}
	requireCountMatchesDisk(t, s, 0)
}

// A durable same-signer envelope on an expiring pin makes it permanent.
func TestDurableEnvelopeMakesExpiringPinPermanent(t *testing.T) {
	s := pinTestStore(t)
	a, aPub := pinKey(t)
	now := time.Now().Unix()
	mustPost(t, s, a, "app:m", "a", now, false, tokenRule(aPub))
	requireCountMatchesDisk(t, s, 1)
	mustPost(t, s, a, "app:m", "d", now+1, true, tokenRule(aPub))
	if pin := storedPin(t, s, "app:m"); pin.ExpiresAtMs != 0 {
		t.Fatalf("pin still expires: %+v", pin)
	}
	requireCountMatchesDisk(t, s, 0)
}

// The declared (operator) set turns an expiring pin of the same signer into a
// permanent operator pin.
func TestDeclaredRuleResetsExpiry(t *testing.T) {
	s := pinTestStore(t)
	a, aPub := pinKey(t)
	mustPost(t, s, a, "app:dc", "a", time.Now().Unix(), false, tokenRule(aPub))
	if n, err := s.ApplyDeclaredTopicRules(map[string]string{"app:dc": aPub}); err != nil || n != 1 {
		t.Fatalf("apply = %d, %v", n, err)
	}
	pin := storedPin(t, s, "app:dc")
	if pin.ExpiresAtMs != 0 || pin.Source != RuleSourceOperator {
		t.Fatalf("pin = %+v", pin)
	}
	requireCountMatchesDisk(t, s, 0)
}

// The TTL is seconds: through the real clock, a 1 s pin lapses within about a
// second and its expiry is about one second after receipt, not a minute.
func TestPinTTLIsSecondsOnTheRealClock(t *testing.T) {
	s := pinTestStore(t)
	a, aPub := pinKey(t)
	before := time.Now().UnixMilli()
	postTTL(t, s, a, "app:ttl", "a", 1, tokenRule(aPub))
	pin := storedPin(t, s, "app:ttl")
	if pin == nil || pin.ExpiresAtMs == 0 || pin.ExpiresAtMs-before > 3000 {
		t.Fatalf("pin expiry is not about 1 s ahead: %+v (before %d)", pin, before)
	}
	if s.TopicRule("app:ttl") == nil {
		t.Fatal("pin not live right after the claim")
	}
	time.Sleep(1500 * time.Millisecond)
	if s.TopicRule("app:ttl") != nil || s.TopicRuleSetter("app:ttl") != "" {
		t.Fatal("pin still live after its TTL")
	}
}

func TestListTopicRulesIsTruncatedAtItsLimit(t *testing.T) {
	s := pinTestStore(t)
	total := MaxRulePinList + 5
	s.pinMu.Lock()
	for i := 0; i < total; i++ {
		topic := fmt.Sprintf("app:list%05d", i)
		if err := s.putRulePinLocked(&RulePin{Topic: topic, Signer: "02aa", Source: RuleSourceOperator}); err != nil {
			s.pinMu.Unlock()
			t.Fatal(err)
		}
	}
	s.pinMu.Unlock()
	pins, n, err := s.ListTopicRules()
	if err != nil {
		t.Fatal(err)
	}
	if len(pins) != MaxRulePinList || n != total {
		t.Fatalf("listed %d of total %d, want %d of %d", len(pins), n, MaxRulePinList, total)
	}
}

func TestSameSignerNoChangeWritesNothing(t *testing.T) {
	s := pinTestStore(t)
	a, aPub := pinKey(t)
	now := time.Now().Unix()
	mustPost(t, s, a, "app:nw", "a", now, true, tokenRule(aPub))
	env := &Envelope{Type: "data", Topic: "app:nw", Payload: "again", Timestamp: now, Durable: true, Monetization: tokenRule(aPub)}
	env.Sign(a)
	s.pinMu.Lock()
	next, _, _ := s.nextPinLocked(env, false)
	s.pinMu.Unlock()
	if next != nil {
		t.Fatalf("an unchanged same-signer envelope would rewrite the record: %+v", next)
	}
	// An expiring pin whose expiry moves forward is a change.
	mustPost(t, s, a, "app:nw2", "a", now, false, tokenRule(aPub))
	later := &Envelope{Type: "data", Topic: "app:nw2", Payload: "b", Timestamp: now, TTL: 3000, ReceivedAt: time.Now(), Monetization: tokenRule(aPub)}
	later.Sign(a)
	s.pinMu.Lock()
	next, _, _ = s.nextPinLocked(later, false)
	s.pinMu.Unlock()
	if next == nil {
		t.Fatal("a later expiry did not extend the pin")
	}
}

func TestCapFullWarnsWithoutTopicOrSigner(t *testing.T) {
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	defer slog.SetDefault(old)
	s := pinTestStore(t)
	a, aPub := pinKey(t)
	s.pinMu.Lock()
	s.pinCount = expiringPinCount{n: MaxExpiringPins - 1, loaded: true}
	s.pinMu.Unlock()
	if s.PinCapWarning() != "" {
		t.Fatal("warning below the cap")
	}
	mustPost(t, s, a, "app:secretname", "a", time.Now().Unix(), false, tokenRule(aPub))
	mustPost(t, s, a, "app:other", "a", time.Now().Unix(), false, tokenRule(aPub))
	out := buf.String()
	if !strings.Contains(out, "level=WARN") || !strings.Contains(out, fmt.Sprint(MaxExpiringPins)) {
		t.Fatalf("no cap warning with the count and cap: %q", out)
	}
	if strings.Contains(out, "app:other") || strings.Contains(out, aPub) {
		t.Fatalf("the warning names a topic or signer: %q", out)
	}
	if s.PinCapWarning() == "" {
		t.Fatal("no health warning at the cap")
	}
}
