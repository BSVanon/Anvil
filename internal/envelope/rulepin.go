package envelope

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/util"
)

// A topic's payment or token rule belongs to one signer, pinned per exact
// topic on this node. The first PUBLIC envelope that carries a rule pins its
// signer; afterwards only that signer's envelopes change the rule, and only
// the operator can replace the signer. Resolve reads this one record, never
// the envelopes, so no flood of other keys' envelopes can hide the rule.
//
// One persisted record (tr1:<topic>) per topic, whatever kind of envelope
// formed it. A pin formed by a durable envelope is permanent (ExpiresAtMs 0).
// A pin formed by an ephemeral envelope expires with that envelope; every
// later live public envelope from the pinned signer extends it, whatever its
// signed timestamp, and a durable one makes it permanent. After expiry the
// topic is unclaimed: the record is ignored on read and deleted by the sweep
// (ExpireEphemeral). An operator pin is permanent. While a pin is live no
// other signer's envelope changes anything: the first claimer holds.
//
// Rule updates: the same signer, an envelope whose signed timestamp was not
// 0, and Timestamp >= the recorded one. This works from either kind and under
// a learned or an operator pin. Anything older, or timestamp 0, is only a
// keep-alive and never changes the rule.
//
// Bound: MaxExpiringPins stored expiring pins (lapsed ones count until swept); at the cap a new ephemeral claim
// forms no pin (the envelope is still stored). The node's ephemeral store has
// no count cap of its own, only the TTL bound and ingress rate limits, so this
// is the pin bound. All stored pins count toward CheckDurableCapacity.
//
// Lock order for the whole store: durableMu or mu, then pinMu, then publicMu
// (writeDurableLocked holds pinMu across replaceDurableSummary, which takes
// publicMu). Heartbeat and private envelopes return before pinMu.

var prefixRulePin = []byte("tr1:") // tr1:<topic> -> RulePin JSON

const (
	// RuleSourceLearned: pinned by the first rule-bearing public envelope.
	RuleSourceLearned = "learned"
	// RuleSourceOperator: named by the operator (config or admin).
	RuleSourceOperator = "operator"

	rulePinHeartbeatTopic = "mesh:heartbeat"

	// MaxExpiringPins bounds the stored pins that expire (formed by ephemeral
	// envelopes). A topic is bounded only by the 1 MiB envelope body, so the
	// worst case on disk is this many records of about 1 MiB each (roughly
	// 10 GB). Every stored byte counts toward max_durable_store_mb.
	MaxExpiringPins = 10000
)

// RulePin is the rule-setter of one topic.
type RulePin struct {
	Topic        string        `json:"topic"`
	Signer       string        `json:"signer"`
	Monetization *Monetization `json:"monetization,omitempty"`
	Timestamp    int64         `json:"timestamp"`
	Source       string        `json:"source"`
	// ExpiresAtMs is when the pin lapses (unix milliseconds); 0 is permanent.
	ExpiresAtMs int64 `json:"expires_at_ms,omitempty"`
}

func (p *RulePin) expired(nowMs int64) bool { return p.ExpiresAtMs != 0 && nowMs > p.ExpiresAtMs }

// expiringPinCount counts the stored expiring pin records (lapsed ones the
// sweep has not yet deleted included), guarded by Store.pinMu. It changes only
// when a record is really written or deleted, by its stored kind. It is loaded
// on first use and recounted by every sweep.
type expiringPinCount struct {
	n      int
	loaded bool
}

func rulePinKey(topic string) []byte {
	return append(append([]byte{}, prefixRulePin...), topic...)
}

// RuleBearing reports a monetization that sets a topic rule: passthrough,
// split or token. Absent and free do not.
func RuleBearing(m *Monetization) bool {
	if m == nil {
		return false
	}
	switch m.Model {
	case MonetizationPassthrough, MonetizationSplit, MonetizationToken:
		return true
	}
	return false
}

// rulePinnable: heartbeat and private envelopes never pin or update a pin.
func rulePinnable(env *Envelope) bool {
	return !env.Private && env.Topic != rulePinHeartbeatTopic
}

func (s *Store) readRulePin(topic string) (*RulePin, error) {
	data, err := s.db.Get(rulePinKey(topic), nil)
	if errors.Is(err, leveldb.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	pin := new(RulePin)
	if err := json.Unmarshal(data, pin); err != nil {
		return nil, fmt.Errorf("%w: %v", errPinUnreadable, err)
	}
	return pin, nil
}

// errPinUnreadable marks a stored record that is damaged (not a store fault):
// no retry fixes it, only an operator clear or set does.
var errPinUnreadable = errors.New("unreadable rule pin")

// readLivePin is the topic's pin, or nil when absent or expired.
func (s *Store) readLivePin(topic string) (*RulePin, error) {
	pin, err := s.readRulePin(topic)
	if err != nil || pin == nil || pin.expired(time.Now().UnixMilli()) {
		return nil, err
	}
	return pin, nil
}

// rulePinBytes is the size of the stored pins, so they count toward
// max_durable_store_mb.
func (s *Store) rulePinBytes() int64 {
	var size int64
	iter := s.db.NewIterator(util.BytesPrefix(prefixRulePin), nil)
	defer iter.Release()
	for iter.Next() {
		size += int64(len(iter.Key()) + len(iter.Value()))
	}
	return size
}

// TopicRule is the rule of an exact topic: its live pin's monetization, or nil.
// One key read, no envelope scan.
func (s *Store) TopicRule(topic string) *Monetization {
	mon, _ := s.TopicRuleChecked(topic)
	return mon
}

// TopicRuleChecked is TopicRule, but a store read fault is returned, never
// reported as "no rule" (a retryable fault must not become a different payable
// answer). A stored pin that cannot be decoded is also a fault (it wraps
// ErrRulePinUnavailable): its rule is unknown, so paid reads answer 503 until
// an operator sets or clears the topic's pin.
func (s *Store) TopicRuleChecked(topic string) (*Monetization, error) {
	if topic == "" || topic == rulePinHeartbeatTopic {
		return nil, nil
	}
	pin, err := s.readLivePin(topic)
	if err != nil {
		if errors.Is(err, errPinUnreadable) {
			return nil, fmt.Errorf("%w: %v", ErrRulePinUnavailable, err)
		}
		return nil, err
	}
	if pin == nil {
		return nil, nil
	}
	return pin.Monetization, nil
}

// TopicRuleSetter is the pinned signer of a topic, or "" when none is live.
func (s *Store) TopicRuleSetter(topic string) string {
	if topic == "" || topic == rulePinHeartbeatTopic {
		return ""
	}
	if pin, err := s.readLivePin(topic); err == nil && pin != nil {
		return pin.Signer
	}
	return ""
}

// ruleUpdates reports whether env, already known to be from the pinned signer,
// is a newer rule than one recorded at curTimestamp: its signed timestamp was
// not 0 and is not older. Both the ordinary update and the operator handover's
// second look use it.
func ruleUpdates(env *Envelope, curTimestamp int64) bool {
	return !env.zeroTimestamp && env.Timestamp >= curTimestamp
}

func sameSigner(a, b string) bool { return strings.EqualFold(a, b) }

// envelopeExpiryMs is when the envelope lapses; 0 for a durable one (and for
// one stored without a receive time, which never expires).
func envelopeExpiryMs(env *Envelope) int64 {
	if env.Durable || env.ReceivedAt.IsZero() {
		return 0
	}
	return env.ReceivedAt.Add(time.Duration(env.TTL) * time.Second).UnixMilli()
}

// adjustCountLocked moves the stored expiring-pin count after a record was
// really written or deleted: old is the record it replaced, next the one now
// stored (either may be nil). The caller holds pinMu.
func (s *Store) adjustCountLocked(old, next *RulePin) {
	if !s.pinCount.loaded {
		return // the first count reads the stored records
	}
	if old != nil && old.ExpiresAtMs != 0 {
		s.pinCount.n--
	}
	if next != nil && next.ExpiresAtMs != 0 {
		s.pinCount.n++
	}
}

// expiringCountLocked loads the count once. A scan fault is returned and the
// count stays unloaded, so a later call retries it.
func (s *Store) expiringCountLocked(nowMs int64) (int, error) {
	if !s.pinCount.loaded {
		n, err := s.countExpiringPins()
		if err != nil {
			return 0, err
		}
		s.pinCount.n, s.pinCount.loaded = n, true
	}
	return s.pinCount.n, nil
}

func (s *Store) countExpiringPins() (int, error) {
	n := 0
	iter := s.db.NewIterator(util.BytesPrefix(prefixRulePin), nil)
	defer iter.Release()
	for iter.Next() {
		var pin RulePin
		if json.Unmarshal(iter.Value(), &pin) == nil && pin.ExpiresAtMs != 0 {
			n++
		}
	}
	if err := iter.Error(); err != nil {
		return 0, err
	}
	if testPinCountIterErr != nil { // test seam
		if err := testPinCountIterErr(); err != nil {
			return 0, err
		}
	}
	return n, nil
}

// nextPinLocked is the record to write for a public envelope, or nil for no
// change, plus the stored record it replaces (nil when none; it may be lapsed
// and unswept). A replayed stored envelope (duplicate) forms no pin for a
// topic that holds none; an exact ephemeral replay can still re-form a pin
// after an operator clear, because the ephemeral store keeps no duplicate
// record. The caller holds pinMu, writes the record, and only after the write
// succeeds calls adjustCountLocked(prev, next). The pin follows receive
// order, never the signed timestamp, so a backdated claim cannot win.
//
// A store read fault is returned as an error, so the caller refuses the
// envelope (it is neither stored nor published); a damaged record forms no
// pin and the envelope is still stored.
func (s *Store) nextPinLocked(env *Envelope, duplicate bool) (next, prev *RulePin, err error) {
	if !rulePinnable(env) {
		return nil, nil, nil
	}
	stored, err := s.readRulePin(env.Topic)
	if err != nil {
		if errors.Is(err, errPinUnreadable) {
			return nil, nil, nil // a damaged record is never replaced by an arbitrary claimant
		}
		return nil, nil, fmt.Errorf("%w: read: %v", ErrRulePinUnavailable, err)
	}
	nowMs := time.Now().UnixMilli()
	exp := envelopeExpiryMs(env)
	cur := stored
	if cur != nil && cur.expired(nowMs) {
		cur = nil // lapsed: the topic is unclaimed, but the record is still stored
	}
	if cur == nil {
		if duplicate || !RuleBearing(env.Monetization) { // a replayed stored envelope forms nothing
			return nil, nil, nil
		}
		replacesExpiring := stored != nil && stored.ExpiresAtMs != 0
		if exp != 0 && !replacesExpiring {
			count, cerr := s.expiringCountLocked(nowMs)
			if cerr != nil {
				return nil, nil, fmt.Errorf("%w: count: %v", ErrRulePinUnavailable, cerr)
			}
			if count >= MaxExpiringPins {
				s.warnCapFull()
				return nil, nil, nil
			}
		}
		return &RulePin{Topic: env.Topic, Signer: strings.ToLower(env.Pubkey), Monetization: env.Monetization,
			Timestamp: env.Timestamp, Source: RuleSourceLearned, ExpiresAtMs: exp}, stored, nil
	}
	if !sameSigner(cur.Signer, env.Pubkey) {
		return nil, nil, nil
	}
	upd := *cur
	if cur.ExpiresAtMs != 0 && (exp == 0 || exp > cur.ExpiresAtMs) { // keep-alive
		upd.ExpiresAtMs = exp
	}
	if ruleUpdates(env, cur.Timestamp) { // rule update
		upd.Monetization, upd.Timestamp = env.Monetization, env.Timestamp
	}
	if bytes.Equal(encodePin(&upd), encodePin(cur)) {
		return nil, nil, nil // nothing changed: no rewrite
	}
	return &upd, cur, nil
}

// warnCapFull tells the operator a new ephemeral claim formed no pin. It
// names no topic and no signer. The caller holds pinMu.
func (s *Store) warnCapFull() {
	slog.Warn("expiring topic-rule pins are at the cap; a new ephemeral claim formed no pin",
		"expiring_pins", s.pinCount.n, "cap", MaxExpiringPins)
}

// PinCapWarning is the operator health message while the expiring-pin store
// is at its cap, or "" otherwise.
func (s *Store) PinCapWarning() string {
	s.pinMu.Lock()
	defer s.pinMu.Unlock()
	n, err := s.expiringCountLocked(time.Now().UnixMilli())
	if err != nil {
		return "expiring topic-rule pin count unavailable (store read error)"
	}
	if n < MaxExpiringPins {
		return ""
	}
	return fmt.Sprintf("expiring topic-rule pins are at the cap (%d of %d): new ephemeral-only claims form no pin until pins lapse", n, MaxExpiringPins)
}

func encodePin(pin *RulePin) []byte {
	data, _ := json.Marshal(pin)
	return data
}

// putRulePinLocked writes one pin outside an envelope batch (ephemeral ingest
// and operator changes). The caller holds pinMu.
func (s *Store) putRulePinLocked(pin *RulePin) error {
	return s.db.Put(rulePinKey(pin.Topic), encodePin(pin), nil)
}

// pinEphemeralLocked forms, extends or updates the pin for an ephemeral
// envelope about to be stored, in its own small write. A pin that cannot be
// read or written is an error and the caller must not store the envelope
// (the durable path refuses the same way). The caller holds s.mu.
func (s *Store) pinEphemeralLocked(env *Envelope) error {
	if !rulePinnable(env) {
		return nil
	}
	s.pinMu.Lock()
	defer s.pinMu.Unlock()
	next, prev, err := s.nextPinLocked(env, false)
	if err != nil || next == nil {
		return err
	}
	if err := s.putRulePinLocked(next); err != nil {
		return fmt.Errorf("%w: write: %v", ErrRulePinUnavailable, err)
	}
	s.adjustCountLocked(prev, next)
	return nil
}

// pruneExpiredPins deletes lapsed pins and recounts the live expiring ones.
func (s *Store) pruneExpiredPins() {
	s.pinMu.Lock()
	defer s.pinMu.Unlock()
	nowMs := time.Now().UnixMilli()
	batch := new(leveldb.Batch)
	live := 0
	iter := s.db.NewIterator(util.BytesPrefix(prefixRulePin), nil)
	for iter.Next() {
		var pin RulePin
		if json.Unmarshal(iter.Value(), &pin) != nil {
			continue
		}
		switch {
		case pin.expired(nowMs):
			batch.Delete(append([]byte{}, iter.Key()...))
		case pin.ExpiresAtMs != 0:
			live++
		}
	}
	iter.Release()
	if batch.Len() > 0 && s.db.Write(batch, nil) != nil {
		return
	}
	s.pinCount.n, s.pinCount.loaded = live, true
}
