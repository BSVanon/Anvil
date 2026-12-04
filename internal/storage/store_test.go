package storage

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type testClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *testClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

const testGiB = int64(1) << 30

func testOptions(dir string, clock *testClock) Options {
	return Options{
		Dir: dir, Enabled: true, MaxBytes: 1 << 20, MinFreeBytes: 5 * testGiB, MaxObjectBytes: 1 << 20,
		MinRetentionMinutes: 60, MaxRetentionMinutes: 525600, Now: clock.Now,
		FreeBytes: func(string) (int64, error) { return 100 * testGiB, nil },
	}
}

func newTestStore(t *testing.T, mutate func(*Options)) (*Store, *testClock) {
	t.Helper()
	clock := &testClock{now: time.Unix(1_800_000_000, 0)}
	opts := testOptions(filepath.Join(t.TempDir(), DirName), clock)
	if mutate != nil {
		mutate(&opts)
	}
	s, err := Open(opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s, clock
}

func putBytes(t *testing.T, s *Store, data []byte, uploader string) Object {
	t.Helper()
	res, err := s.Reserve(int64(len(data)), 60, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	obj, err := s.Put(res.ID, bytes.NewReader(data), PutMeta{Uploader: uploader, MimeType: "text/plain", RetentionMinutes: 60})
	if err != nil {
		t.Fatal(err)
	}
	return obj
}

// TestStorageConcurrentReservationsNeverOvershootCap reserves, writes and
// releases from many goroutines at once and checks, under -race, that used
// plus reserved never passes the cap and exactly the space that fits is
// granted.
func TestStorageConcurrentReservationsNeverOvershootCap(t *testing.T) {
	const size, slots = 1024, 64
	s, _ := newTestStore(t, func(o *Options) { o.MaxBytes = size * slots })
	var wg sync.WaitGroup
	var mu sync.Mutex
	granted := 0
	stop := make(chan struct{})
	overshoot := make(chan Status, 1)
	go func() {
		for {
			select {
			case <-stop:
				return
			default:
			}
			if st := s.Status(); st.Used+st.Reserved > st.MaxBytes {
				select {
				case overshoot <- st:
				default:
				}
			}
		}
	}()
	for i := 0; i < 8*slots; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			res, err := s.Reserve(size, 60, time.Minute)
			if errors.Is(err, ErrCapReached) {
				return
			}
			if err != nil {
				t.Error(err)
				return
			}
			mu.Lock()
			granted++
			mu.Unlock()
			if i%2 == 0 {
				data := bytes.Repeat([]byte{byte(i), byte(i >> 8)}, size/2)
				if _, err := s.Put(res.ID, bytes.NewReader(data), PutMeta{Uploader: "u", RetentionMinutes: 60}); err != nil {
					t.Error(err)
				}
			}
		}(i)
	}
	wg.Wait()
	close(stop)
	select {
	case st := <-overshoot:
		t.Fatalf("used %d + reserved %d passed the cap %d", st.Used, st.Reserved, st.MaxBytes)
	default:
	}
	st := s.Status()
	if granted != slots || st.Used+st.Reserved != size*slots {
		t.Fatalf("granted %d, used %d, reserved %d; want %d slots filling the cap", granted, st.Used, st.Reserved, slots)
	}
	if _, err := s.Reserve(1, 60, time.Minute); !errors.Is(err, ErrCapReached) {
		t.Fatalf("reserve past a full cap = %v, want ErrCapReached", err)
	}
}

func TestStorageReleaseAndExpiryGiveSpaceBack(t *testing.T) {
	s, clock := newTestStore(t, func(o *Options) { o.MaxBytes = 2048 })
	first, err := s.Reserve(1024, 60, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	second, err := s.Reserve(1024, 60, 2*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Reserve(1, 60, time.Minute); !errors.Is(err, ErrCapReached) {
		t.Fatalf("reserve over cap = %v", err)
	}
	s.Release(first.ID)
	s.Release(first.ID) // a second release is a no-op
	if st := s.Status(); st.Reserved != 1024 {
		t.Fatalf("reserved after release = %d, want 1024", st.Reserved)
	}
	clock.Advance(2 * time.Minute)
	if dropped := s.ExpireReservations(); dropped != 1 {
		t.Fatalf("expired %d reservations, want 1", dropped)
	}
	if _, err := s.Put(second.ID, strings.NewReader("late"), PutMeta{RetentionMinutes: 60}); !errors.Is(err, ErrReservationNotFound) {
		t.Fatalf("put after expiry = %v, want ErrReservationNotFound", err)
	}
	if st := s.Status(); st.Reserved != 0 || st.Used != 0 {
		t.Fatalf("status after expiry = %+v", st)
	}
	assertNoUploadTemps(t, s)
}

func TestStorageFloorRefusesWhateverTheCap(t *testing.T) {
	free := 5*testGiB + 3000
	s, _ := newTestStore(t, func(o *Options) {
		o.MaxBytes, o.MaxObjectBytes = 1<<40, 1<<30
		o.FreeBytes = func(string) (int64, error) { return free, nil }
	})
	if err := s.CheckFits(4000, 60); !errors.Is(err, ErrFloorReached) {
		t.Fatalf("check past the floor = %v, want ErrFloorReached", err)
	}
	if err := s.CheckFits(3000, 60); !errors.Is(err, ErrFloorReached) {
		t.Fatalf("check exactly at the floor = %v, want ErrFloorReached", err)
	}
	if _, err := s.Reserve(2000, 60, time.Minute); err != nil {
		t.Fatal(err)
	}
	// The open reservation counts against free space until it is written.
	if _, err := s.Reserve(1500, 60, time.Minute); !errors.Is(err, ErrFloorReached) {
		t.Fatalf("second reserve = %v, want ErrFloorReached", err)
	}
	if st := s.Status(); st.FloorReached() {
		t.Fatalf("floor reported reached with %d free above it", *st.FreeDisk-st.Reserved-st.Floor)
	}
	free = 5*testGiB + 2000
	if st := s.Status(); !st.FloorReached() {
		t.Fatal("floor not reported reached")
	}
}

func TestStorageQuoteCheckReservesNothing(t *testing.T) {
	s, _ := newTestStore(t, func(o *Options) { o.MaxBytes = 1000; o.MaxObjectBytes = 800 })
	for i := 0; i < 10; i++ {
		if err := s.CheckFits(700, 60); err != nil {
			t.Fatal(err)
		}
	}
	if st := s.Status(); st.Reserved != 0 {
		t.Fatalf("reserved after checks = %d", st.Reserved)
	}
	cases := []struct {
		size, retention int64
		want            error
	}{
		{0, 60, ErrInvalidSize}, {801, 60, ErrObjectTooLarge}, {10, 59, ErrInvalidRetention},
		{10, 525601, ErrInvalidRetention},
	}
	for _, c := range cases {
		if err := s.CheckFits(c.size, c.retention); !errors.Is(err, c.want) {
			t.Errorf("CheckFits(%d, %d) = %v, want %v", c.size, c.retention, err, c.want)
		}
	}
}

func TestStorageContentAddressedAndCountedOnce(t *testing.T) {
	s, _ := newTestStore(t, nil)
	data := []byte("same bytes twice")
	a := putBytes(t, s, data, "uploader-a")
	b := putBytes(t, s, data, "uploader-b")
	sum := sha256.Sum256(data)
	if a.Hash != hex.EncodeToString(sum[:]) || a.Hash != b.Hash || a.ID == b.ID {
		t.Fatalf("objects = %+v %+v", a, b)
	}
	entries, err := os.ReadDir(filepath.Join(s.Options().Dir, objectsDirName))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != a.Hash {
		t.Fatalf("objects dir = %v, want one file named by the hash", entries)
	}
	if st := s.Status(); st.Used != int64(len(data)) || st.Reserved != 0 || st.FileCount != 2 {
		t.Fatalf("status = %+v", st)
	}
	file, obj, ok, err := s.OpenContent(b.ID)
	if err != nil || !ok {
		t.Fatalf("open = %v %v", ok, err)
	}
	got, _ := io.ReadAll(file)
	file.Close()
	if !bytes.Equal(got, data) || obj.Uploader != "uploader-b" {
		t.Fatalf("content = %q, object %+v", got, obj)
	}
}

func TestStoragePutRefusesOversizeAndKeepsReservation(t *testing.T) {
	s, _ := newTestStore(t, nil)
	res, err := s.Reserve(4, 60, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Put(res.ID, strings.NewReader("too long"), PutMeta{RetentionMinutes: 60}); !errors.Is(err, ErrBodyTooLarge) {
		t.Fatalf("oversize put = %v", err)
	}
	if _, err := s.Put(res.ID, strings.NewReader(""), PutMeta{RetentionMinutes: 60}); !errors.Is(err, ErrEmptyBody) {
		t.Fatalf("empty put = %v", err)
	}
	if _, err := s.Put(res.ID, strings.NewReader("fits"), PutMeta{RetentionMinutes: 60}); err != nil {
		t.Fatalf("retry = %v", err)
	}
	assertNoUploadTemps(t, s)
}

func TestStorageLoweringCapRefusesNewAndKeepsFiles(t *testing.T) {
	clock := &testClock{now: time.Unix(1_800_000_000, 0)}
	opts := testOptions(filepath.Join(t.TempDir(), DirName), clock)
	s, err := Open(opts)
	if err != nil {
		t.Fatal(err)
	}
	obj := putBytes(t, s, bytes.Repeat([]byte("x"), 4096), "u")
	s.Close()
	opts.MaxBytes = 1024
	s, err = Open(opts)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if st := s.Status(); st.Used != 4096 || st.FileCount != 1 {
		t.Fatalf("status after reopen = %+v", st)
	}
	if _, err := s.Reserve(1, 60, time.Minute); !errors.Is(err, ErrCapReached) {
		t.Fatalf("reserve under a lowered cap = %v", err)
	}
	file, _, ok, err := s.OpenContent(obj.ID)
	if err != nil || !ok {
		t.Fatalf("stored file after lowering the cap: ok=%v err=%v", ok, err)
	}
	file.Close()
}

func TestStorageFindAndListHideExpired(t *testing.T) {
	s, clock := newTestStore(t, nil)
	a := putBytes(t, s, []byte("alpha"), "uploader-a")
	putBytes(t, s, []byte("beta"), "uploader-b")
	if got, ok, err := s.FindByHash(a.Hash, "uploader-b"); err != nil || ok {
		t.Fatalf("another uploader found %+v", got)
	}
	if got, ok, _ := s.FindByHash(a.Hash, ""); !ok || got.ID != a.ID {
		t.Fatalf("any-uploader find = %+v %v", got, ok)
	}
	if mine, _, _ := s.List("uploader-a", false, 100); len(mine) != 1 || mine[0].ID != a.ID {
		t.Fatalf("own list = %+v", mine)
	}
	if all, truncated, _ := s.List("", false, 1); len(all) != 1 || !truncated {
		t.Fatalf("bounded list = %+v truncated=%v", all, truncated)
	}
	clock.Advance(61 * time.Minute)
	if _, ok, _ := s.FindByHash(a.Hash, "uploader-a"); ok {
		t.Fatal("expired object found")
	}
	if live, _, _ := s.List("", false, 100); len(live) != 0 {
		t.Fatalf("expired objects listed: %+v", live)
	}
	if every, _, _ := s.List("", true, 100); len(every) != 2 {
		t.Fatalf("operator list with expired = %+v", every)
	}
	if _, _, ok, _ := s.OpenContent(a.ID); ok {
		t.Fatal("expired content served")
	}
}

func TestStorageCheckCapCountsFreeSpaceAndStoredBytes(t *testing.T) {
	s, _ := newTestStore(t, nil)
	putBytes(t, s, bytes.Repeat([]byte("y"), 1000), "u")
	opts := s.Options()
	opts.FreeBytes = func(string) (int64, error) { return 5000, nil }
	opts.MaxBytes = 6000
	if err := CheckCap(opts); err != nil {
		t.Fatalf("cap within free plus stored refused: %v", err)
	}
	opts.MaxBytes = 6001
	if err := CheckCap(opts); err == nil || !strings.Contains(err.Error(), "more than this disk can hold") {
		t.Fatalf("cap over the disk = %v", err)
	}
	opts.Enabled = false
	if err := CheckCap(opts); err != nil {
		t.Fatalf("disabled storage refused: %v", err)
	}
	// Before install the data dir does not exist; its nearest parent is read.
	missing := Options{Enabled: true, MaxBytes: 1, Dir: filepath.Join(t.TempDir(), "not", "yet", DirName)}
	if err := CheckCap(missing); err != nil {
		t.Fatalf("cap check before the data dir exists: %v", err)
	}
}

func TestStorageObjectIDsAreRandomBase58(t *testing.T) {
	seen := make(map[string]bool)
	for i := 0; i < 100; i++ {
		id, err := newObjectID()
		if err != nil || !validObjectID(id) || seen[id] {
			t.Fatalf("object id %q (err %v)", id, err)
		}
		seen[id] = true
	}
	for _, bad := range []string{"", "0OIl", strings.Repeat("1", 40), "../../etc"} {
		if validObjectID(bad) {
			t.Errorf("%q accepted as an object id", bad)
		}
	}
}

func TestStorageParseAndFormatBytes(t *testing.T) {
	cases := map[string]int64{"500G": 500 << 30, "1.5 TB": 3 << 39, "200GiB": 200 << 30, "4096": 4096, "2t": 2 << 40}
	for text, want := range cases {
		if got, err := ParseBytes(text); err != nil || got != want {
			t.Errorf("ParseBytes(%q) = %d, %v; want %d", text, got, err, want)
		}
	}
	for _, bad := range []string{"", "lots", "-5G", "0"} {
		if _, err := ParseBytes(bad); err == nil {
			t.Errorf("ParseBytes(%q) accepted", bad)
		}
	}
	if got := FormatBytes(500 << 30); got != "500.0G" {
		t.Errorf("FormatBytes = %q", got)
	}
}

func assertNoUploadTemps(t *testing.T, s *Store) {
	t.Helper()
	entries, _ := os.ReadDir(filepath.Join(s.Options().Dir, objectsDirName))
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".upload-") {
			t.Fatalf("temporary upload file left behind: %s", entry.Name())
		}
	}
}
