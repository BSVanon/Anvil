package api

import (
	"log/slog"
	"net/http"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/storage"
)

func TestPaidUploadRestoreDeadlines(t *testing.T) {
	const originalWindow = time.Hour
	for _, test := range []string{"slow startup", "storage error", "expired hold"} {
		t.Run(test, func(t *testing.T) {
			dir := t.TempDir()
			writer := openPaidResults(dir, slog.Default())
			loadedAt := writer.loadedAt
			storageStart := loadedAt.Add(24 * time.Hour)
			var elapsed atomic.Int64
			opts := storage.Options{
				Dir: filepath.Join(dir, storage.DirName), UploadWindowMinutes: 1,
				Now: func() time.Time { return storageStart.Add(time.Duration(elapsed.Load())) },
			}
			openStorage := func() *storage.Store {
				t.Helper()
				store, err := storage.Open(opts)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = store.Close() })
				return store
			}
			keys := []string{strings.Repeat("ab", 32), strings.Repeat("cd", 32)}
			ids := make(map[string]string)
			for _, key := range keys {
				id, err := storage.NewObjectID()
				if err != nil {
					t.Fatal(err)
				}
				ids[key] = id
				holdDeadline := storageStart.Add(originalWindow)
				if test == "expired hold" {
					holdDeadline = storageStart
				}
				replyDeadline := loadedAt.Add(originalWindow)
				writer.save(key, paidResult{
					TxID: key, Status: http.StatusOK, Window: originalWindow, Expires: replyDeadline,
					Reservation: &storage.Reservation{ID: id, Size: 1, RetentionMinutes: 60,
						Uploader: "uploader", UploadExpiry: storageStart.Add(originalWindow), Expires: holdDeadline},
				}, replyDeadline)
			}
			results := &paidResultStore{
				dir: writer.dir, logger: writer.logger, entries: make(map[string]paidResultEntry),
				maxCount: writer.maxCount, maxBytes: writer.maxBytes,
				now: func() time.Time { return loadedAt.Add(time.Duration(elapsed.Load())) },
			}
			if err := results.load(dir, loadedAt); err != nil {
				t.Fatal(err)
			}
			results.writeRecord = results.write
			store := openStorage()
			switch test {
			case "slow startup":
				results.writeRecord = func(name string, data []byte) (bool, error) {
					elapsed.CompareAndSwap(0, int64(10*time.Second))
					return results.write(name, data)
				}
			case "storage error":
				if err := store.Close(); err != nil {
					t.Fatal(err)
				}
			}
			results.restoreUploads(store)
			if test == "expired hold" {
				if len(results.entries) != 0 || store.Status().Reserved != 0 {
					t.Fatal("expired holds were restored")
				}
				return
			}
			for _, key := range keys {
				record, _, err := results.read(key + ".json")
				if err != nil || !record.Expires.Equal(loadedAt.Add(time.Minute)) || record.Window != time.Minute ||
					record.Reservation == nil || !record.Reservation.Expires.Equal(storageStart.Add(time.Minute)) {
					t.Fatalf("reply and hold cap did not reach disk for %s: %+v (%v)", test, record, err)
				}
				if test == "storage error" {
					if _, ok := results.find(key, key, record.Binding); ok {
						t.Fatal("reply replayed before storage recovery")
					}
				} else if hold, ok := store.Reservation(ids[key]); !ok || !hold.Expires.Equal(record.Reservation.Expires) {
					t.Fatal("live hold differs from the capped deadline")
				}
			}
			if test == "storage error" {
				results.restoreUploads(openStorage())
				for _, key := range keys {
					if _, ok := results.find(key, key, paidResultBinding{}); !ok {
						t.Fatal("reply unavailable after storage recovery")
					}
				}
			}
		})
	}
}
