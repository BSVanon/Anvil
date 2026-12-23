package envelope

import (
	"crypto/sha256"
	"encoding/binary"
	"errors"

	"github.com/syndtr/goleveldb/leveldb"
)

type SourceKind uint8

const (
	SourceLocal SourceKind = iota + 1
	SourceOpen
	SourceMember
	SourceClass
)

type EgressFloor uint8

const (
	EgressPublicOK EgressFloor = iota + 1
	EgressMembersOnly
)

const (
	classExposureNone uint8 = iota
	classExposurePrivate
	classExposurePublic
	originRecordVersion = 1
	originRecordSize    = 44
)

var prefixOrigin = []byte("o2:")

// Origin is local storage metadata. It is deliberately kept outside Envelope
// so no mesh or HTTP wire representation can serialize it.
type Origin struct {
	Kind          SourceKind
	ClassID       uint64
	ClassExposure string
	Floor         EgressFloor
}

func LocalOrigin() Origin {
	return Origin{Kind: SourceLocal, Floor: EgressPublicOK}
}

func OpenOrigin() Origin {
	return Origin{Kind: SourceOpen, Floor: EgressPublicOK}
}

func MemberOrigin() Origin {
	return Origin{Kind: SourceMember, Floor: EgressMembersOnly}
}

func ClassOrigin(classID uint64, public bool) Origin {
	exposure := "private"
	floor := EgressMembersOnly
	if public {
		exposure = "public"
		floor = EgressPublicOK
	}
	return Origin{Kind: SourceClass, ClassID: classID, ClassExposure: exposure, Floor: floor}
}

func validOrigin(origin Origin) bool {
	switch origin.Kind {
	case SourceLocal, SourceOpen:
		return origin.ClassID == 0 && origin.ClassExposure == "" && origin.Floor == EgressPublicOK
	case SourceMember:
		return origin.ClassID == 0 && origin.ClassExposure == "" && origin.Floor == EgressMembersOnly
	case SourceClass:
		return origin.ClassID != 0 &&
			(origin.ClassExposure == "private" && origin.Floor == EgressMembersOnly ||
				origin.ClassExposure == "public" && origin.Floor == EgressPublicOK)
	default:
		return false
	}
}

func normalizeOrigin(origin Origin) Origin {
	if !validOrigin(origin) {
		return MemberOrigin()
	}
	return origin
}

func originSideKey(primary []byte) []byte {
	key := append([]byte{}, prefixOrigin...)
	return append(key, primary...)
}

// encodeOriginRecord writes the record in the one form every release reads. A
// release that does not know a record version rewrites it as members-only at
// its next start, so the version never changes; what a later release needs to
// remember about an envelope goes in its own key family (see countMarkKey).
func encodeOriginRecord(origin Origin, stored []byte) []byte {
	origin = normalizeOrigin(origin)
	record := make([]byte, originRecordSize)
	record[0] = originRecordVersion
	record[1] = byte(origin.Kind)
	record[2] = byte(origin.Floor)
	if origin.ClassExposure == "private" {
		record[3] = classExposurePrivate
	} else if origin.ClassExposure == "public" {
		record[3] = classExposurePublic
	}
	binary.BigEndian.PutUint64(record[4:12], origin.ClassID)
	digest := sha256.Sum256(stored)
	copy(record[12:], digest[:])
	return record
}

func decodeOriginRecord(record, stored []byte) (Origin, bool) {
	if len(record) != originRecordSize || record[0] != originRecordVersion {
		return MemberOrigin(), false
	}
	origin := Origin{
		Kind:    SourceKind(record[1]),
		Floor:   EgressFloor(record[2]),
		ClassID: binary.BigEndian.Uint64(record[4:12]),
	}
	switch record[3] {
	case classExposurePrivate:
		origin.ClassExposure = "private"
	case classExposurePublic:
		origin.ClassExposure = "public"
	case classExposureNone:
	default:
		return MemberOrigin(), false
	}
	digest := sha256.Sum256(stored)
	if !validOrigin(origin) || !equalDigest(record[12:], digest[:]) {
		return MemberOrigin(), false
	}
	return origin, true
}

func equalDigest(a, b []byte) bool {
	if len(a) != len(b) {
		return false
	}
	var different byte
	for i := range a {
		different |= a[i] ^ b[i]
	}
	return different == 0
}

func (s *Store) durableOrigin(primary, stored []byte) Origin {
	record, err := s.db.Get(originSideKey(primary), nil)
	if err != nil {
		return MemberOrigin()
	}
	origin, ok := decodeOriginRecord(record, stored)
	if !ok {
		return MemberOrigin()
	}
	return origin
}

// durableOriginChecked is durableOrigin for the ingest write path. A missing or
// undecodable side record keeps the fail-closed fallback (legacy envelopes
// predate it); any other read error is a store fault.
func (s *Store) durableOriginChecked(primary, stored []byte) (Origin, error) {
	var readErr error
	if testOriginReadErr != nil { // test seam
		readErr = testOriginReadErr()
	}
	var record []byte
	if readErr == nil {
		record, readErr = s.db.Get(originSideKey(primary), nil)
	}
	if errors.Is(readErr, leveldb.ErrNotFound) {
		return MemberOrigin(), nil
	}
	if readErr != nil {
		return MemberOrigin(), storeFault("read envelope origin", readErr)
	}
	origin, ok := decodeOriginRecord(record, stored)
	if !ok {
		return MemberOrigin(), nil
	}
	return origin, nil
}

// StoredOriginFor returns fail-closed metadata and whether the exact envelope
// is the item currently stored under its primary key.
func (s *Store) StoredOriginFor(env *Envelope) (Origin, bool) {
	if env == nil {
		return MemberOrigin(), false
	}
	if !env.Durable {
		s.mu.RLock()
		stored, ok := s.ephemeral[env.Key()]
		origin := s.ephemeralOrigins[env.Key()]
		s.mu.RUnlock()
		if !ok || envelopeOrderID(stored) != envelopeOrderID(env) {
			return MemberOrigin(), false
		}
		return normalizeOrigin(origin), true
	}
	primary := durablePrimaryKey(env.Topic, env.Key())
	stored, err := s.db.Get(primary, nil)
	if err != nil {
		return MemberOrigin(), false
	}
	current, err := UnmarshalEnvelope(stored)
	if err != nil || envelopeOrderID(current) != envelopeOrderID(env) {
		return MemberOrigin(), false
	}
	return s.durableOrigin(primary, stored), true
}

// OriginFor returns fail-closed metadata for the exact current envelope.
func (s *Store) OriginFor(env *Envelope) Origin {
	origin, _ := s.StoredOriginFor(env)
	return origin
}

func (s *Store) existingDurableOrigin(primary, stored []byte, old, next *Envelope, proposed Origin) (Origin, error) {
	if old == nil || envelopeOrderID(old) != envelopeOrderID(next) {
		return normalizeOrigin(proposed), nil
	}
	return s.durableOriginChecked(primary, stored)
}
