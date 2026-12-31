package lookups

import (
	"encoding/binary"
	"errors"
	"math"
	"sync"

	"github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/syndtr/goleveldb/leveldb"
)

const identityClockKey = "lk_identity:clock"

var (
	errIdentityClockInvalid   = errors.New("invalid stored identity clock")
	errIdentityClockExhausted = errors.New("identity clock exhausted")
)

type identityClock struct {
	mu    sync.Mutex
	value int64
	now   func() int64
}

// SetAdmissionClockForTest injects the wall clock used by live admissions.
func (s *IdentityLookupService) SetAdmissionClockForTest(now func() int64) {
	lookupIndexMu.Lock()
	defer lookupIndexMu.Unlock()
	s.writer.clock.now = now
}

// seedIdentityClock reads the durable clock and every identity item from
// the same snapshot, before the writer starts admitting records.
func seedIdentityClock(db *leveldb.DB, now func() int64) (*identityClock, error) {
	snapshot, err := db.GetSnapshot()
	if err != nil {
		return nil, storage.WrapReadError(err)
	}
	defer snapshot.Release()
	var value int64
	raw, err := snapshot.Get([]byte(identityClockKey), nil)
	switch {
	case err == nil:
		if len(raw) != 8 || binary.BigEndian.Uint64(raw) > math.MaxInt64 {
			return nil, errIdentityClockInvalid
		}
		value = int64(binary.BigEndian.Uint64(raw))
	case !errors.Is(err, leveldb.ErrNotFound):
		return nil, storage.WrapReadError(err)
	}

	err = scanPrefix(snapshot, []byte(identityItemPrefix), func(key, body []byte) error {
		rec := decodeIdentityRecord(body, string(key[len(identityItemPrefix):]))
		switch rec.kind {
		case identityRecordV1Kind:
			value = max(value, rec.v1.AdmittedAt)
		case identityRecordV2Kind:
			value = max(value, rec.v2.AdmittedAt)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if now == nil {
		now = nowUnixNano
	}
	return &identityClock{value: value, now: now}, nil
}

// next returns the timestamp and the bytes the writer includes in its batch.
func (c *identityClock) next() (int64, []byte, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.value == math.MaxInt64 {
		return 0, nil, errIdentityClockExhausted
	}
	c.value = max(c.now(), c.value+1)
	return c.value, identityClockBytes(c.value), nil
}

// observe raises the clock for a record whose original timestamp is kept.
func (c *identityClock) observe(value int64) []byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.value = max(c.value, value)
	return identityClockBytes(c.value)
}

func identityClockBytes(value int64) []byte {
	return binary.BigEndian.AppendUint64(nil, uint64(value))
}
