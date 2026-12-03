package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/spv"
)

func TestGetBEEFNotFound(t *testing.T) {
	srv := testServer(t)
	req := httptest.NewRequest("GET", "/tx/0000000000000000000000000000000000000000000000000000000000000000/beef", nil)
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)

	if w.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d", w.Code)
	}
}

func TestGetBEEFBadTxid(t *testing.T) {
	srv := testServer(t)
	req := httptest.NewRequest("GET", "/tx/short/beef", nil)
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d", w.Code)
	}
}

func TestBEEFCORSExposesSourceAndSubjectHeaders(t *testing.T) {
	srv := testServer(t)
	req := httptest.NewRequest(http.MethodGet, "/tx/0000000000000000000000000000000000000000000000000000000000000000/beef", nil)
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)
	exposed := w.Header().Get("Access-Control-Expose-Headers")
	for _, header := range []string{
		"X-Overlay-Gasp-Enabled", "X-Overlay-Gasp-Initial-Sync-Done",
		"X-Overlay-Gasp-Last-Sync-Unix", "X-Overlay-Gasp-Interval-Secs",
		"X-BEEF-Source", "X-BEEF-Subject-Proven",
	} {
		if !strings.Contains(exposed, header) {
			t.Errorf("exposed headers %q missing %s", exposed, header)
		}
	}
}

// --- Auth ---

func TestBroadcastRequiresAuth(t *testing.T) {
	srv := testServer(t)
	req := httptest.NewRequest("POST", "/broadcast", strings.NewReader("{}"))
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)

	if w.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", w.Code)
	}
}

func TestBroadcastWithValidAuth(t *testing.T) {
	srv := testServer(t)
	req := httptest.NewRequest("POST", "/broadcast", strings.NewReader("garbage"))
	req.Header.Set("Authorization", "Bearer test-token")
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)

	// Should not be 401 — will be 422 due to invalid BEEF
	if w.Code == http.StatusUnauthorized {
		t.Fatal("should not be 401 with valid token")
	}
}

func TestBroadcastRejectsInvalidBEEF(t *testing.T) {
	srv := testServer(t)
	req := httptest.NewRequest("POST", "/broadcast", strings.NewReader("not beef at all"))
	req.Header.Set("Authorization", "Bearer test-token")
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)

	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422, got %d: %s", w.Code, w.Body.String())
	}

	var resp BroadcastResponse
	json.NewDecoder(w.Body).Decode(&resp)
	if resp.Confidence != spv.ConfidenceInvalid {
		t.Fatalf("expected confidence=invalid, got %s", resp.Confidence)
	}
}

func TestBroadcastReturnsStructuredResponse(t *testing.T) {
	srv := testServer(t)
	req := httptest.NewRequest("POST", "/broadcast", strings.NewReader("bad beef"))
	req.Header.Set("Authorization", "Bearer test-token")
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)

	var resp BroadcastResponse
	json.NewDecoder(w.Body).Decode(&resp)
	if resp.Confidence == "" {
		t.Fatal("expected a confidence level in the response")
	}
	if resp.TxID != "" && resp.Confidence != spv.ConfidenceInvalid {
		// If valid, structured fields should be present
		t.Logf("txid=%s confidence=%s stored=%v mempool=%v", resp.TxID, resp.Confidence, resp.Stored, resp.Mempool)
	}
}

// --- Auth default: no token = writes disabled ---

func TestBroadcastDisabledWithNoToken(t *testing.T) {
	srv := testServerNoAuth(t)
	req := httptest.NewRequest("POST", "/broadcast", strings.NewReader("anything"))
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)

	if w.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when no auth token configured, got %d", w.Code)
	}
}

// --- JSON body parsing ---

func TestBroadcastAcceptsJSON(t *testing.T) {
	srv := testServer(t)
	body := `{"beef": "deadbeef"}`
	req := httptest.NewRequest("POST", "/broadcast", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer test-token")
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)

	// Should parse the JSON and attempt to validate the hex
	// deadbeef is not valid BEEF, so expect 422
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422, got %d: %s", w.Code, w.Body.String())
	}
}

func TestBroadcastEmptyBody(t *testing.T) {
	srv := testServer(t)
	req := httptest.NewRequest("POST", "/broadcast", nil)
	req.Header.Set("Authorization", "Bearer test-token")
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for empty body, got %d", w.Code)
	}
}

// --- End-to-end: POST /broadcast -> GET /tx/{txid}/beef ---
