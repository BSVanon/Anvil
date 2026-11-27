package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/headers"
)

// diffCheckStore is a header store whose observe-only difficulty counters
// are fixed by the test.
type diffCheckStore struct {
	*headers.Store
	stats headers.DifficultyCheckStats
}

func (d diffCheckStore) DifficultyCheck() headers.DifficultyCheckStats { return d.stats }

// TestStatusShowsDifficultyCheck: /status and /stats carry the header store's
// observe-only difficulty check under headers.difficulty_check, an added
// field next to the existing ones, and a counted mismatch adds no warning.
func TestStatusShowsDifficultyCheck(t *testing.T) {
	t.Run("a fresh store", func(t *testing.T) {
		srv := testServer(t)
		for _, path := range []string{"/status", "/stats"} {
			hdrs, dc := difficultyCheckIn(t, srv, path)
			if dc["mode"] != "observe" || dc["checked"] != float64(0) || dc["mismatches"] != float64(0) {
				t.Errorf("%s: difficulty_check %v, want observe mode and zero counts", path, dc)
			}
			if _, ok := dc["last_mismatch"]; ok {
				t.Errorf("%s: last_mismatch present before any mismatch: %v", path, dc)
			}
			for _, key := range []string{"height", "work", "hash"} {
				if _, ok := hdrs[key]; !ok {
					t.Errorf("%s: headers.%s missing beside difficulty_check", path, key)
				}
			}
		}
	})

	t.Run("after a mismatch", func(t *testing.T) {
		srv := testServer(t)
		hs, ok := srv.headerStore.(*headers.Store)
		if !ok {
			t.Fatal("expected a concrete *headers.Store in tests")
		}
		last := headers.DifficultyMismatch{
			Height:       976123,
			Hash:         strings.Repeat("ab", 32),
			ExpectedBits: "0x18207256",
			ActualBits:   "0x18207257",
			At:           "2026-11-26T12:00:00Z",
		}
		srv.headerStore = diffCheckStore{Store: hs, stats: headers.DifficultyCheckStats{
			Mode: "observe", Checked: 7, Mismatches: 2, LastMismatch: &last,
		}}
		for _, path := range []string{"/status", "/stats"} {
			_, dc := difficultyCheckIn(t, srv, path)
			if dc["mode"] != "observe" || dc["checked"] != float64(7) || dc["mismatches"] != float64(2) {
				t.Errorf("%s: difficulty_check %v, want 7 checked and 2 mismatches", path, dc)
			}
			lm, _ := dc["last_mismatch"].(map[string]interface{})
			want := map[string]interface{}{
				"height": float64(976123), "hash": last.Hash,
				"expected_bits": "0x18207256", "actual_bits": "0x18207257", "at": "2026-11-26T12:00:00Z",
			}
			if len(lm) != len(want) {
				t.Errorf("%s: last_mismatch %v, want %v", path, lm, want)
			}
			for k, v := range want {
				if lm[k] != v {
					t.Errorf("%s: last_mismatch.%s = %v, want %v", path, k, lm[k], v)
				}
			}
		}
	})
}

// difficultyCheckIn GETs path and returns its headers object and the
// difficulty_check object inside it, failing if the response carries a
// warning about header bits or difficulty.
func difficultyCheckIn(t *testing.T, srv *Server, path string) (map[string]interface{}, map[string]interface{}) {
	t.Helper()
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
	if w.Code != http.StatusOK {
		t.Fatalf("%s: status %d", path, w.Code)
	}
	var body map[string]interface{}
	if err := json.NewDecoder(w.Body).Decode(&body); err != nil {
		t.Fatalf("decode %s: %v", path, err)
	}
	if warnings, ok := body["warnings"].([]interface{}); ok {
		for _, warning := range warnings {
			msg := strings.ToLower(warning.(string))
			if strings.Contains(msg, "difficulty") || strings.Contains(msg, "bits") {
				t.Fatalf("%s: an observe-only warning: %q", path, warning)
			}
		}
	}
	hdrs, ok := body["headers"].(map[string]interface{})
	if !ok {
		t.Fatalf("%s: no headers object: %v", path, body)
	}
	dc, ok := hdrs["difficulty_check"].(map[string]interface{})
	if !ok {
		t.Fatalf("%s: no headers.difficulty_check: %v", path, hdrs)
	}
	return hdrs, dc
}
