package envelope

import (
	"errors"
	"strings"
	"testing"
	"time"
)

// An expiring-pin count scan that faults refuses the first rule-bearing
// ephemeral envelope as a store fault, writes nothing, and leaves the count
// unloaded so the retry counts correctly.
func TestPinCountScanFaultRefusesIngestAndRetries(t *testing.T) {
	s := pinTestStore(t)
	a, aPub := pinKey(t)
	testPinCountIterErr = func() error { return errors.New("injected scan fault") }
	t.Cleanup(func() { testPinCountIterErr = nil })

	now := time.Now().Unix()
	err := pinPost(t, s, a, "app:cnt", "x", now, false, false, tokenRule(aPub))
	if !errors.Is(err, ErrStoreFault) || !errors.Is(err, ErrRulePinUnavailable) {
		t.Fatalf("ingest on a count fault = %v; want ErrStoreFault and ErrRulePinUnavailable", err)
	}
	s.mu.RLock()
	stored := len(s.ephemeral)
	s.mu.RUnlock()
	if stored != 0 {
		t.Fatalf("%d envelopes stored after the refusal", stored)
	}
	testPinCountIterErr = nil
	if pin, rerr := s.readRulePin("app:cnt"); rerr != nil || pin != nil {
		t.Fatalf("a pin was written on the refusal: %+v, %v", pin, rerr)
	}

	mustPost(t, s, a, "app:cnt", "x", now, false, tokenRule(aPub))
	cached, disk := pinCountAndDisk(s)
	if cached != 1 || disk != 1 {
		t.Fatalf("count after the retry = cached %d, disk %d; want 1, 1", cached, disk)
	}
}

// The operator health reader answers a fixed message on a count fault, never
// the raw store error, and does not mark the count loaded.
func TestPinCapWarningOnCountFaultIsFixedAndNotCached(t *testing.T) {
	s := pinTestStore(t)
	testPinCountIterErr = func() error { return errors.New("secret /var/lib/path leveldb detail") }
	t.Cleanup(func() { testPinCountIterErr = nil })
	msg := s.PinCapWarning()
	if msg != "expiring topic-rule pin count unavailable (store read error)" {
		t.Fatalf("warning = %q", msg)
	}
	if strings.Contains(msg, "secret") || strings.Contains(msg, "leveldb") {
		t.Fatalf("warning leaks the raw error: %q", msg)
	}
	s.pinMu.Lock()
	loaded := s.pinCount.loaded
	s.pinMu.Unlock()
	if loaded {
		t.Fatal("a failed count was marked loaded")
	}
}

// A read fault on the stored origin side record refuses the re-ingest as a
// store fault and leaves the stored record intact; a missing record keeps the
// legacy fail-closed fallback with no error.
func TestDurableOriginReadFaultIsStoreFaultAndMissingRecordFallsBack(t *testing.T) {
	s := pinTestStore(t)
	a, _ := pinKey(t)
	env := &Envelope{Type: "data", Topic: "app:org", Payload: "x", Timestamp: time.Now().Unix(), Durable: true}
	env.Sign(a)
	if err := s.IngestFrom(env, OpenOrigin()); err != nil {
		t.Fatal(err)
	}
	primary := durablePrimaryKey(env.Topic, env.Key())
	if got := s.OriginFor(env); got.Floor != OpenOrigin().Floor {
		t.Fatalf("setup: origin = %+v", got)
	}

	testOriginReadErr = func() error { return errors.New("injected origin read fault") }
	err := s.IngestFrom(env, OpenOrigin())
	testOriginReadErr = nil
	if !errors.Is(err, ErrStoreFault) {
		t.Fatalf("re-ingest on an origin read fault = %v; want ErrStoreFault", err)
	}
	stored, gerr := s.db.Get(primary, nil)
	if gerr != nil {
		t.Fatal(gerr)
	}
	record, gerr := s.db.Get(originSideKey(primary), nil)
	if gerr != nil {
		t.Fatal(gerr)
	}
	if origin, ok := decodeOriginRecord(record, stored); !ok || origin.Floor != OpenOrigin().Floor {
		t.Fatalf("the stored origin record changed: %+v ok=%v", origin, ok)
	}

	if err := s.db.Delete(originSideKey(primary), nil); err != nil {
		t.Fatal(err)
	}
	if err := s.IngestFrom(env, OpenOrigin()); err != nil {
		t.Fatalf("re-ingest with a missing side record = %v; want no error", err)
	}
	if got := s.OriginFor(env); got.Floor != MemberOrigin().Floor {
		t.Fatalf("missing side record origin = %+v; want members-only", got)
	}
}
