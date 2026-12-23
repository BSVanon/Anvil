package envelope

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/syndtr/goleveldb/leveldb/util"
)

func postTTL(t *testing.T, s *Store, key *ec.PrivateKey, topic, payload string, ttl int, mon *Monetization) {
	t.Helper()
	env := &Envelope{Type: "data", Topic: topic, Payload: payload, TTL: ttl, Timestamp: time.Now().Unix(), Monetization: mon}
	env.Sign(key)
	if err := s.Ingest(env); err != nil {
		t.Fatal(err)
	}
}

func TestStoredPinBytesCountTowardCapacity(t *testing.T) {
	s := pinTestStore(t)
	s.SetMaxDurableStoreMB(1)
	a, aPub := pinKey(t)
	mustPost(t, s, a, "app:cap", "a", time.Now().Unix(), true, tokenRule(aPub))
	pinBytes := s.rulePinBytes()
	if pinBytes == 0 {
		t.Fatal("durable rule envelope wrote no pin")
	}
	// Every envelope here is stored by this version, so its index and origin
	// entries count with it. Summed from the key families directly, not from
	// the helper under test.
	var durable int64
	for _, prefix := range [][]byte{prefixDurable, prefixExactAll, prefixExactPublic, prefixPublicPull, prefixGossipPublic, prefixGossipNoHeartbeat, prefixGossipPublicNoHeartbeat, prefixOrigin, prefixCountMark} {
		iter := s.db.NewIterator(util.BytesPrefix(prefix), nil)
		for iter.Next() {
			durable += int64(len(iter.Key()) + len(iter.Value()))
		}
		iter.Release()
	}
	if size, _ := s.CheckDurableCapacity(); size != durable+pinBytes {
		t.Fatalf("capacity size %d, want durable %d + pins %d", size, durable, pinBytes)
	}
}

// A replayed timestamp-0 envelope may form a pin but never rolls one back.
func TestTimestampZeroNeverUpdatesAPin(t *testing.T) {
	for _, durable := range []bool{true, false} {
		t.Run(fmt.Sprintf("durable=%v", durable), func(t *testing.T) {
			s := pinTestStore(t)
			a, aPub := pinKey(t)
			now := time.Now().Unix()
			mustPost(t, s, a, "app:z", "new", now-5, durable, tokenRule(aPub))
			if err := pinPost(t, s, a, "app:z", "legacy", 0, durable, false, payRule(1)); err != nil {
				t.Fatal(err)
			}
			if got := s.TopicRule("app:z"); got == nil || got.Model != MonetizationToken {
				t.Fatalf("a timestamp-0 replay rolled the rule back: %+v", got)
			}
			// On an unpinned topic it still forms a pin.
			if err := pinPost(t, s, a, "app:z2", "legacy", 0, durable, false, payRule(1)); err != nil {
				t.Fatal(err)
			}
			if got := s.TopicRule("app:z2"); got == nil || got.PriceSats != 1 {
				t.Fatalf("a timestamp-0 envelope could not form a pin: %+v", got)
			}
		})
	}
}

// Set skips a stored envelope dated beyond the skew, so the signer is not
// locked out of later updates.
func TestSetTopicRuleSignerSkipsFutureDatedEnvelopes(t *testing.T) {
	s := pinTestStore(t)
	a, aPub := pinKey(t)
	now := time.Now().Unix()
	s.SetMaxFutureSkew(86400)
	mustPost(t, s, a, "app:s", "honest", now-50, true, payRule(2))
	mustPost(t, s, a, "app:s", "future", now+80000, true, payRule(8))
	s.SetMaxFutureSkew(600)
	// Stored order is by timestamp, so the future one is newest.
	pin, err := s.SetTopicRuleSigner("app:s", aPub)
	if err != nil || pin == nil {
		t.Fatalf("set = %+v, %v", pin, err)
	}
	if pin.Monetization == nil || pin.Monetization.PriceSats != 2 || pin.Timestamp > now+600 {
		t.Fatalf("set adopted %+v at %d, want the honest envelope", pin.Monetization, pin.Timestamp)
	}
	mustPost(t, s, a, "app:s", "update", now, true, payRule(5))
	if got := s.TopicRule("app:s"); got == nil || got.PriceSats != 5 {
		t.Fatalf("the signer was locked out: %+v", got)
	}
}

// A long topic can be pinned, set, listed and cleared.
func TestLongTopicCanBeSetAndCleared(t *testing.T) {
	s := pinTestStore(t)
	_, aPub := pinKey(t)
	topic := "x:" + strings.Repeat("t", 5000)
	if _, err := s.SetTopicRuleSigner(topic, aPub); err != nil {
		t.Fatal(err)
	}
	if pins, total, _ := s.ListTopicRules(); total != 1 || pins[0].Topic != topic {
		t.Fatalf("list = %d pins", total)
	}
	if ok, err := s.ClearTopicRule(topic); err != nil || !ok {
		t.Fatalf("clear = %v, %v", ok, err)
	}
}

// Heartbeat and private envelopes never wait on pinMu.
func TestHeartbeatAndPrivateIngestDoNotTakePinMu(t *testing.T) {
	s := pinTestStore(t)
	a, aPub := pinKey(t)
	s.pinMu.Lock()
	defer s.pinMu.Unlock()
	done := make(chan error, 3)
	go func() {
		done <- pinPost(t, s, a, "mesh:heartbeat", "hb", time.Now().Unix(), false, false, tokenRule(aPub))
	}()
	go func() {
		done <- pinPost(t, s, a, "app:priv", "p", time.Now().Unix(), false, true, tokenRule(aPub))
	}()
	go func() {
		done <- pinPost(t, s, a, "app:privd", "p", time.Now().Unix(), true, true, tokenRule(aPub))
	}()
	for i := 0; i < 3; i++ {
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("ingest waited on pinMu")
		}
	}
}

// The skew bound is exact: now+skew is the last accepted second.
func TestFutureSkewBoundaryIsExact(t *testing.T) {
	s := pinTestStore(t)
	now := time.Now()
	if s.tooFarAhead(now.Unix()+600, now) {
		t.Fatal("+600 refused")
	}
	if !s.tooFarAhead(now.Unix()+601, now) {
		t.Fatal("+601 accepted")
	}
	a, _ := pinKey(t)
	if err := pinPost(t, s, a, "app:b", "ok", time.Now().Unix()+600, true, false, nil); err != nil {
		t.Fatalf("+600 refused at ingest: %v", err)
	}
	if err := pinPost(t, s, a, "app:b", "no", time.Now().Unix()+700, true, false, nil); !errors.Is(err, ErrFutureTimestamp) {
		t.Fatalf("+700 = %v", err)
	}
}
