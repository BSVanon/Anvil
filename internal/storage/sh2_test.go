package storage

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestRestartMidUploadDropsReservationAndPartialFiles(t *testing.T) {
	clock := &testClock{now: time.Unix(1_800_000_000, 0)}
	opts := testOptions(filepath.Join(t.TempDir(), DirName), clock)
	store, err := Open(opts)
	if err != nil {
		t.Fatal(err)
	}
	objectID, err := NewObjectID()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.ReserveUpload(
		objectID, 1024, 60, "02"+string(make([]byte, 64)),
		clock.Now().Add(65*time.Minute), "", time.Hour,
	); err != nil {
		t.Fatal(err)
	}
	objects := filepath.Join(opts.Dir, objectsDirName)
	partial := filepath.Join(objects, ".upload-interrupted")
	orphan := filepath.Join(objects, "recordless-content")
	if err := os.WriteFile(partial, []byte("partial"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(orphan, []byte("orphan"), 0o600); err != nil {
		t.Fatal(err)
	}
	if status := store.Status(); status.Reserved != 1024 {
		t.Fatalf("reserved before restart = %d", status.Reserved)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	reopened, err := Open(opts)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if status := reopened.Status(); status.Reserved != 0 || status.Used != 0 || status.FileCount != 0 {
		t.Fatalf("status after restart = %+v", status)
	}
	if _, ok := reopened.Reservation(objectID); ok {
		t.Fatal("reservation survived restart")
	}
	for _, path := range []string{partial, orphan} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("restart left %s: %v", filepath.Base(path), err)
		}
	}
}

func TestUploadMustStartBeforeDeadlineAndFinishWithinGrace(t *testing.T) {
	clock := &testClock{now: time.Unix(1_800_000_000, 0)}
	store, err := Open(testOptions(filepath.Join(t.TempDir(), DirName), clock))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	putAcross := func(advance time.Duration) (string, error) {
		t.Helper()
		res, err := store.Reserve(3, 60, time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		clock.Advance(59 * time.Second)
		reader, writer := io.Pipe()
		done := make(chan error, 1)
		go func() {
			_, putErr := store.Put(res.ID, reader, PutMeta{RetentionMinutes: 60})
			done <- putErr
		}()
		if _, err := writer.Write([]byte("a")); err != nil {
			t.Fatal(err)
		}
		clock.Advance(advance)
		if _, err := writer.Write([]byte("bc")); err != nil {
			t.Fatal(err)
		}
		if err := writer.Close(); err != nil {
			t.Fatal(err)
		}
		return res.ID, <-done
	}
	if _, err := putAcross(60 * time.Minute); err != nil {
		t.Fatalf("in-time upload = %v", err)
	}
	lateID, err := putAcross(61 * time.Minute)
	if !errors.Is(err, ErrReservationNotFound) {
		t.Fatalf("past-grace upload = %v, want ErrReservationNotFound", err)
	}
	if status := store.Status(); status.Reserved != 0 {
		t.Fatalf("past-grace upload kept %d reserved bytes", status.Reserved)
	}
	store.Release(lateID)
	if status := store.Status(); status.Reserved != 0 {
		t.Fatalf("second release changed reserved bytes to %d", status.Reserved)
	}
	res, err := store.Reserve(3, 60, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	clock.Advance(time.Minute)
	if _, err := store.Put(res.ID, io.LimitReader(&zeroReader{}, 3), PutMeta{RetentionMinutes: 60}); !errors.Is(err, ErrReservationNotFound) {
		t.Fatalf("upload starting at deadline = %v, want ErrReservationNotFound", err)
	}
	assertNoUploadTemps(t, store)
}

type zeroReader struct{}

func (*zeroReader) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = 0
	}
	return len(p), nil
}

func TestExpiryUnlinkFailureKeepsRecordForRetry(t *testing.T) {
	fail := true
	store, clock := newTestStore(t, func(o *Options) {
		o.Remove = func(path string) error {
			if fail {
				return errors.New("unlink refused")
			}
			return os.Remove(path)
		}
	})
	obj := putBytes(t, store, []byte("retry expiry"), "02aa")
	clock.Advance(61 * time.Minute)
	if _, err := store.ExpireObjects(); err == nil {
		t.Fatal("expiry accepted a failed unlink")
	}
	if _, ok, err := store.Get(obj.ID); err != nil || !ok {
		t.Fatalf("failed unlink lost cleanup record: ok=%v err=%v", ok, err)
	}
	if status := store.Status(); status.FileCount != 1 || status.Used != obj.Size {
		t.Fatalf("failed unlink changed accounting: %+v", status)
	}
	fail = false
	if count, err := store.ExpireObjects(); err != nil || count != 1 {
		t.Fatalf("retry expiry = %d, %v", count, err)
	}
	if _, ok, _ := store.Get(obj.ID); ok {
		t.Fatal("successful retry kept the record")
	}
}
