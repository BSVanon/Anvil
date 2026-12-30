package headers_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/api"
	"github.com/BSVanon/Anvil/internal/headers"
)

// TestStatusShowsNoStorageErrorText serves, through the API, a store whose
// reads of its checkpoint block and of a header in the rules' window fail
// with a real file-system error, whose text names a file and its path.
// /status and /stats report both only in fixed text, in the fields and in
// the warnings, and the log records fixed error classes. It lives here rather than
// in package api because only this package's tests can make a store's reads
// fail.
func TestStatusShowsNoStorageErrorText(t *testing.T) {
	logs := headers.CaptureLogForTest(t)
	dir := filepath.Join(t.TempDir(), "headers")
	const fileName = "000123.ldb"
	_, readErr := os.Open(filepath.Join(dir, fileName))
	if readErr == nil || !strings.Contains(readErr.Error(), dir) || !strings.Contains(readErr.Error(), fileName) {
		t.Fatalf("want a read error naming %s in %s, got %v", fileName, dir, readErr)
	}

	s := headers.SeedRealStoreForTest(t, 976100)
	headers.FailHeaderReadsForTest(s, func(h uint32) error {
		if h == 976000 || h == 976050 {
			return readErr
		}
		return nil
	})
	if err := s.AddHeaders(976101, headers.RealHeadersForTest(t, 976101, 976101)); err != nil {
		t.Fatalf("the real block 976101: %v", err)
	}

	const fixed = "storage read error (see the node log)"
	srv := api.NewServer(api.ServerConfig{HeaderStore: s})
	for _, path := range []string{"/status", "/stats"} {
		w := httptest.NewRecorder()
		srv.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		if w.Code != http.StatusOK {
			t.Fatalf("%s: status %d", path, w.Code)
		}
		body := w.Body.String()
		for _, leak := range []string{dir, fileName, "no such file"} {
			if strings.Contains(body, leak) {
				t.Errorf("%s shows %q:\n%s", path, leak, body)
			}
		}
		var got struct {
			Headers struct {
				Checkpoint struct{ State, Error string } `json:"checkpoint"`
				Rules      struct {
					Damage *struct {
						Height      uint32
						Kind, Error string
					} `json:"damage"`
				} `json:"rules"`
			} `json:"headers"`
			Warnings []string `json:"warnings"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		if cp := got.Headers.Checkpoint; cp.State != headers.CheckpointUnreadable || cp.Error != fixed {
			t.Errorf("%s: checkpoint %+v, want unreadable with error %q", path, cp, fixed)
		}
		if d := got.Headers.Rules.Damage; d == nil || d.Height != 976050 || d.Kind != "unreadable" || d.Error != fixed {
			t.Errorf("%s: damage %+v, want 976050 unreadable with error %q", path, d, fixed)
		}
		warned := 0
		for _, w := range got.Warnings {
			if strings.Contains(w, fixed) {
				warned++
			}
		}
		if warned != 2 {
			t.Errorf("%s: %d warnings carry %q, want 2 (checkpoint and damage): %v", path, warned, fixed, got.Warnings)
		}
	}

	out := logs.String()
	for _, field := range []string{"height=976000 kind=unreadable error_class=not_found", "height=976050 kind=unreadable error_class=not_found"} {
		if !strings.Contains(out, field) {
			t.Errorf("the log lacks %q:\n%s", field, out)
		}
	}
	for _, leak := range []string{dir, fileName, "no such file"} {
		if strings.Contains(out, leak) {
			t.Errorf("the log shows %q:\n%s", leak, out)
		}
	}
}
