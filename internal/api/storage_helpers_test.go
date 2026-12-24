package api

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/storage"
)

func init() {
	serviceToggles["storage"] = func(t *testing.T, s *Server, on bool) {
		s.SetStorage(nil, storage.Options{})
		if on {
			store, _ := newStorageTestStore(t, nil)
			s.SetStorage(store, store.Options())
		}
	}
}

type storageTestClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *storageTestClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *storageTestClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

// storageTestAnchor is the fixture clock's starting time. It follows the wall
// clock, because tests that put a deadline on a real connection build it from
// the reservation's times: a fixed date turns those into failures once the
// wall clock passes it. Tests shift it through storageTestAnchorSkew.
var storageTestAnchorSkew time.Duration

func storageTestAnchor() time.Time {
	return time.Now().Add(storageTestAnchorSkew).Truncate(time.Second)
}

const storageTestGiB = int64(1) << 30

// newStorageTestStore opens an enabled store on a temp dir with a fixed
// clock and 100 GiB free.
func newStorageTestStore(t *testing.T, mutate func(*storage.Options)) (*storage.Store, *storageTestClock) {
	t.Helper()
	clock := &storageTestClock{now: storageTestAnchor()}
	opts := storage.Options{
		Dir: filepath.Join(t.TempDir(), storage.DirName), Enabled: true,
		MaxBytes: 10 << 20, MinFreeBytes: 5 * storageTestGiB, MaxObjectBytes: 1 << 20,
		MinRetentionMinutes: 60, MaxRetentionMinutes: 525600, Now: clock.Now,
		FreeBytes: func(string) (int64, error) { return 100 * storageTestGiB, nil },
	}
	if mutate != nil {
		mutate(&opts)
	}
	store, err := storage.Open(opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	return store, clock
}

// putStorageFile stores data for uploader the way an upload will: reserve,
// then write.
func putStorageFile(t *testing.T, store *storage.Store, uploader, mimeType string, data []byte, retention int64) storage.Object {
	t.Helper()
	res, err := store.Reserve(int64(len(data)), retention, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	obj, err := store.Put(res.ID, bytes.NewReader(data), storage.PutMeta{
		Uploader: uploader, MimeType: mimeType, RetentionMinutes: retention,
	})
	if err != nil {
		t.Fatal(err)
	}
	return obj
}

// storageRequest sends one request to the server's handler and returns the
// recorder.
func storageRequest(t *testing.T, srv *Server, method, target, body string, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, target, reader)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)
	return w
}

// storageCodedError decodes the canonical error shape.
func storageCodedError(t *testing.T, w *httptest.ResponseRecorder) (status, code, description string) {
	t.Helper()
	var body struct {
		Status      string `json:"status"`
		Code        string `json:"code"`
		Description string `json:"description"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode %q: %v", w.Body.String(), err)
	}
	return body.Status, body.Code, body.Description
}

func requireCORS(t *testing.T, w *httptest.ResponseRecorder, what string) {
	t.Helper()
	if w.Header().Get("Access-Control-Allow-Origin") != "*" {
		t.Errorf("%s: no CORS origin header (status %d, headers %v)", what, w.Code, w.Header())
	}
}
