package envelope

import (
	"errors"
	"fmt"

	"github.com/syndtr/goleveldb/leveldb"
)

// testGossipReadErr is a test seam: an error it returns for "row" or "origin"
// stands in for a LevelDB read fault in the checked catch-up reads. Nil in
// production.
var testGossipReadErr func(stage string) error

// SetGossipReadFaultForTest makes checked catch-up reads of stage ("row" or
// "origin") fail with err until it is called again with nil. Tests only.
func SetGossipReadFaultForTest(stage string, err error) {
	if err == nil {
		testGossipReadErr = nil
		return
	}
	testGossipReadErr = func(got string) error {
		if got == stage {
			return err
		}
		return nil
	}
}

func (s *Store) checkedGet(key []byte, stage string) ([]byte, error) {
	if testGossipReadErr != nil {
		if err := testGossipReadErr(stage); err != nil {
			return nil, err
		}
	}
	return s.db.Get(key, nil)
}

// QueryGossipTopicPrefixChecked is QueryGossipTopicPrefix for a responder that
// must not mistake its own read failure for a short page: a failed row or
// origin read is an error. A row whose origin record is absent or undecodable
// is withheld as before.
func (s *Store) QueryGossipTopicPrefixChecked(topic string, limit int, after PageCursor, allowMembersOnly, includeHeartbeat bool) ([]*Envelope, error) {
	return s.queryGossipTopicPrefix(topic, limit, after, allowMembersOnly, includeHeartbeat, true)
}

// checkedGossipRow returns nil for a row deleted since it was indexed, and
// public=false for a row whose origin is not public or is uncertain.
func (s *Store) checkedGossipRow(primary []byte, publicOriginOnly bool) (stored []byte, public bool, err error) {
	stored, err = s.checkedGet(primary, "row")
	if errors.Is(err, leveldb.ErrNotFound) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("read gossip envelope: %w", err)
	}
	if !publicOriginOnly {
		return stored, true, nil
	}
	origin, err := s.checkedDurableOrigin(primary, stored)
	return stored, origin.Floor == EgressPublicOK, err
}

func (s *Store) checkedDurableOrigin(primary, stored []byte) (Origin, error) {
	record, err := s.checkedGet(originSideKey(primary), "origin")
	if errors.Is(err, leveldb.ErrNotFound) {
		return MemberOrigin(), nil
	}
	if err != nil {
		return MemberOrigin(), fmt.Errorf("read envelope origin: %w", err)
	}
	origin, ok := decodeOriginRecord(record, stored)
	if !ok {
		return MemberOrigin(), nil
	}
	return origin, nil
}

// StoredOriginForChecked is StoredOriginFor with read failures reported.
// An absent or undecodable origin record is the fail-closed member origin.
func (s *Store) StoredOriginForChecked(env *Envelope) (Origin, bool, error) {
	if env == nil || !env.Durable {
		origin, ok := s.StoredOriginFor(env)
		return origin, ok, nil
	}
	primary := durablePrimaryKey(env.Topic, env.Key())
	stored, err := s.checkedGet(primary, "row")
	if errors.Is(err, leveldb.ErrNotFound) {
		return MemberOrigin(), false, nil
	}
	if err != nil {
		return MemberOrigin(), false, fmt.Errorf("read gossip envelope: %w", err)
	}
	current, err := UnmarshalEnvelope(stored)
	if err != nil || envelopeOrderID(current) != envelopeOrderID(env) {
		return MemberOrigin(), false, nil
	}
	origin, err := s.checkedDurableOrigin(primary, stored)
	return origin, err == nil, err
}
