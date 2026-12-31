package lookups

import (
	"encoding/binary"
	"errors"
	"math"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/syndtr/goleveldb/leveldb"
)

func TestIdentityClockSeedAndRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lookup")
	db, err := leveldb.OpenFile(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	put := func(key string, value []byte) {
		t.Helper()
		if err := db.Put([]byte(key), value, nil); err != nil {
			t.Fatal(err)
		}
	}
	put(identityClockKey, binary.BigEndian.AppendUint64(nil, 5))
	rec := identityRecordFixture()
	rec.AdmittedAt = 70
	v2, _, err := encodeIdentityRecord(rec)
	if err != nil {
		t.Fatal(err)
	}
	put(identityItemPrefix+rec.Tiebreak, v2)
	now := int64(10)
	wall := func() int64 { return now }
	next := func(clock *identityClock, want int64) []byte {
		t.Helper()
		got, value, err := clock.next()
		if err != nil || got != want || len(value) != 8 || binary.BigEndian.Uint64(value) != uint64(want) {
			t.Fatalf("next() = %d, %x, %v, want %d and its durable bytes", got, value, err, want)
		}
		return value
	}
	seed := func() *identityClock {
		t.Helper()
		clock, err := seedIdentityClock(db, wall)
		if err != nil {
			t.Fatal(err)
		}
		return clock
	}
	next(seed(), 71)

	for digit, value := range map[string]string{
		"c": `{"identity_key":"legacy","admitted_at":1000}`,
		"d": `{"identity_key":"legacy","admitted_at":-1}`,
		"e": `{"v":2,"admitted_at":9223372036854775807}`,
		"f": `{"V":2,"identity_key":"legacy","admitted_at":9999}`,
	} {
		put(identityItemPrefix+strings.Repeat(digit, 64)+":0", []byte(value))
	}
	clock := seed()
	next(clock, 1001)
	now = 1200
	next(clock, 1200)
	now = 0
	next(clock, 1201)
	for _, at := range []int64{1500, 1000} {
		if value := clock.observe(at); len(value) != 8 || binary.BigEndian.Uint64(value) != 1500 {
			t.Fatalf("observe(%d) = %x", at, value)
		}
	}
	value := next(clock, 1501)
	stored, err := db.Get([]byte(identityClockKey), nil)
	if err != nil || len(stored) != 8 || binary.BigEndian.Uint64(stored) != 5 {
		t.Fatalf("clock wrote to LevelDB by itself: %x, %v", stored, err)
	}
	put(identityClockKey, value)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := leveldb.OpenFile(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	db = reopened
	next(seed(), 1502)
}

func TestIdentityClockInvalidAndExhausted(t *testing.T) {
	db := newIdentityLookup(t).db
	put := func(value []byte) {
		t.Helper()
		if err := db.Put([]byte(identityClockKey), value, nil); err != nil {
			t.Fatal(err)
		}
	}
	for _, value := range [][]byte{nil, {0}, make([]byte, 9), binary.BigEndian.AppendUint64(nil, 1<<63)} {
		put(value)
		if clock, err := seedIdentityClock(db, nil); clock != nil || !errors.Is(err, errIdentityClockInvalid) {
			t.Fatalf("seed(%x) = %v, %v, want errIdentityClockInvalid", value, clock, err)
		}
	}

	put(binary.BigEndian.AppendUint64(nil, math.MaxInt64))
	clock, err := seedIdentityClock(db, nil)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, value, err := clock.next(); value != nil || !errors.Is(err, errIdentityClockExhausted) {
			t.Fatalf("next() gave %x, %v, want errIdentityClockExhausted", value, err)
		}
	}
	if value := clock.observe(0); binary.BigEndian.Uint64(value) != math.MaxInt64 {
		t.Fatalf("exhausted clock wrapped to %x", value)
	}
}

func TestIdentityClockConcurrentNext(t *testing.T) {
	const workers, calls = 32, 64
	var count atomic.Int64
	clock, err := seedIdentityClock(newIdentityLookup(t).db, func() int64 {
		if count.Add(1) <= workers*calls/2 {
			return 10000
		}
		return 100
	})
	if err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	start := make(chan struct{})
	values := make(chan int64, workers*calls)
	for range workers {
		wg.Go(func() {
			<-start
			var prior int64
			for range calls {
				got, value, err := clock.next()
				if err != nil || got <= prior || len(value) != 8 || binary.BigEndian.Uint64(value) != uint64(got) {
					t.Errorf("next() = %d, %x, %v, prior %d", got, value, err, prior)
					return
				}
				prior = got
				values <- got
			}
		})
	}
	close(start)
	wg.Wait()
	close(values)
	seen := make(map[int64]bool)
	for value := range values {
		if seen[value] || value < 10000 || value >= 10000+workers*calls {
			t.Errorf("duplicate or out-of-range value %d", value)
		}
		seen[value] = true
	}
	if len(seen) != workers*calls {
		t.Errorf("got %d distinct values, want %d", len(seen), workers*calls)
	}
}
