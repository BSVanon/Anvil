package envelope

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/syndtr/goleveldb/leveldb/util"
)

// MaxRulePinScan bounds the scan for the newest envelope of a signer the
// operator names.
const MaxRulePinScan = 10000

// MaxRulePinList is the most pins one listing returns.
const MaxRulePinList = 1000

// SetTopicRuleSigner makes signer the rule-setter of topic with source
// operator and no expiry, replacing any pin. The recorded rule is the signer's
// newest stored public envelope on the topic that is not dated past the skew
// (nil until the signer posts one). It scans first and then commits ONE
// persisted write of the final pin, so a reader sees the old rule until the
// commit and never a signer with no rule. A scan error returns an error and
// writes nothing. An envelope from the signer that arrives during the scan is
// caught by a second look after the commit, which only ever moves the pin to a
// newer rule, never to none.
func (s *Store) SetTopicRuleSigner(topic, signer string) (*RulePin, error) {
	signer = strings.ToLower(signer)
	if topic == "" || signer == "" {
		return nil, errors.New("topic and signer are required")
	}
	newest, err := s.newestSignerEnvelope(topic, signer)
	if err != nil {
		return nil, fmt.Errorf("scan topic for the signer's rule: %w", err)
	}
	pin := &RulePin{Topic: topic, Signer: signer, Source: RuleSourceOperator}
	if newest != nil {
		pin.Monetization, pin.Timestamp = newest.Monetization, newest.Timestamp
	}
	s.pinMu.Lock()
	err = s.replacePinLocked(pin)
	s.pinMu.Unlock()
	if err != nil {
		return nil, err
	}
	// Catch-up, best effort: the pin above is already complete and valid.
	late, scanErr := s.newestSignerEnvelope(topic, signer)
	if scanErr != nil || late == nil || !ruleUpdates(late, pin.Timestamp) {
		return pin, nil
	}
	s.pinMu.Lock()
	defer s.pinMu.Unlock()
	cur, readErr := s.readRulePin(topic)
	if readErr != nil || cur == nil || !strings.EqualFold(cur.Signer, signer) || !ruleUpdates(late, cur.Timestamp) {
		return pin, nil
	}
	before := encodePin(cur)
	cur.Monetization, cur.Timestamp = late.Monetization, late.Timestamp
	if bytes.Equal(before, encodePin(cur)) {
		return cur, nil // the same rule again: nothing to write
	}
	if s.putRulePinLocked(cur) != nil {
		return pin, nil
	}
	return cur, nil
}

// scanPublicForSigner is the store scan the set operation uses; a test swaps
// it to fail the scan.
var scanPublicForSigner = (*Store).ScanPublicExactTopic

// newestSignerEnvelope is the signer's newest stored public envelope on the
// topic. One dated beyond the skew would lock the signer out of every later
// update, so the scan skips it (as the migration does).
func (s *Store) newestSignerEnvelope(topic, signer string) (*Envelope, error) {
	var newest *Envelope
	now := time.Now()
	err := scanPublicForSigner(s, topic, MaxRulePinScan, 0, func(env *Envelope) bool {
		if strings.EqualFold(env.Pubkey, signer) && !s.tooFarAhead(env.Timestamp, now) {
			newest = env
			return false
		}
		return true
	})
	return newest, err
}

// replacePinLocked writes pin over whatever the topic holds, keeping the
// expiring-pin count right. The caller holds pinMu.
func (s *Store) replacePinLocked(pin *RulePin) error {
	old, _ := s.readRulePin(pin.Topic)
	if err := s.putRulePinLocked(pin); err != nil {
		return err
	}
	s.adjustCountLocked(old, pin)
	return nil
}

// ClearTopicRule removes a topic's pin; the next rule-bearing public envelope
// pins anew. It reports whether a live pin existed (an expired record is
// removed but reported as not found).
func (s *Store) ClearTopicRule(topic string) (bool, error) {
	s.pinMu.Lock()
	defer s.pinMu.Unlock()
	cur, err := s.readRulePin(topic)
	if err != nil {
		return false, s.db.Delete(rulePinKey(topic), nil) // a damaged record can be cleared
	}
	if cur == nil {
		return false, nil
	}
	if err := s.db.Delete(rulePinKey(topic), nil); err != nil {
		return false, err
	}
	s.adjustCountLocked(cur, nil)
	return !cur.expired(time.Now().UnixMilli()), nil
}

// ListTopicRules returns up to MaxRulePinList live pins in topic order (the
// stored order) and the total of live pins. An unreadable record is counted
// but not listed; an expired one is neither.
func (s *Store) ListTopicRules() ([]RulePin, int, error) {
	iter := s.db.NewIterator(util.BytesPrefix(prefixRulePin), nil)
	defer iter.Release()
	nowMs := time.Now().UnixMilli()
	var pins []RulePin
	total := 0
	for iter.Next() {
		var pin RulePin
		if err := json.Unmarshal(iter.Value(), &pin); err == nil && pin.expired(nowMs) {
			continue
		}
		total++
		if len(pins) < MaxRulePinList && json.Unmarshal(iter.Value(), &pin) == nil {
			pins = append(pins, pin)
		}
	}
	if err := iter.Error(); err != nil {
		return nil, 0, fmt.Errorf("list rule pins: %w", err)
	}
	return pins, total, nil
}

// AnyTopicRule visits rule keys without the admin list's result limit.
// The predicate resolves the rule with its usual expiry and visibility checks.
func (s *Store) AnyTopicRule(matches func(topic string) bool) bool {
	iter := s.db.NewIterator(util.BytesPrefix(prefixRulePin), nil)
	defer iter.Release()
	for iter.Next() {
		if matches(string(iter.Key()[len(prefixRulePin):])) {
			return true
		}
	}
	return false
}

// ApplyDeclaredTopicRules makes each declared topic's pin name its declared
// signer with source operator and no expiry. A pin that already names that
// signer keeps its recorded rule. It returns how many topics it changed and
// the first error.
func (s *Store) ApplyDeclaredTopicRules(declared map[string]string) (int, error) {
	changed := 0
	var firstErr error
	for topic, signer := range declared {
		s.pinMu.Lock()
		cur, err := s.readLivePin(topic)
		// A nil-rule operator pin (the signer had posted nothing when it was set) is
		// rescanned, not kept: the signer may have posted since.
		if err == nil && cur != nil && cur.Monetization != nil && strings.EqualFold(cur.Signer, signer) {
			if cur.Source != RuleSourceOperator || cur.ExpiresAtMs != 0 {
				next := *cur
				next.Source, next.ExpiresAtMs = RuleSourceOperator, 0
				err = s.replacePinLocked(&next)
				changed++
			}
			s.pinMu.Unlock()
		} else {
			s.pinMu.Unlock()
			_, err = s.SetTopicRuleSigner(topic, signer) // also replaces a damaged record
			changed++
		}
		if err != nil && firstErr == nil {
			firstErr = fmt.Errorf("topic rule %q: %w", topic, err)
		}
	}
	return changed, firstErr
}
