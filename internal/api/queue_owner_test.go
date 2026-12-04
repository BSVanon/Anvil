package api

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/capbox"
)

func TestServerFileStaysWithinLineTarget(t *testing.T) {
	raw, err := os.ReadFile("server.go")
	if err != nil {
		t.Fatal(err)
	}
	if lines := bytes.Count(raw, []byte{'\n'}); lines > 400 {
		t.Fatalf("server.go has %d lines, want at most 400", lines)
	}
}

func TestCapabilityQueueDocsRecommendDerivedSenderKey(t *testing.T) {
	raw, err := os.ReadFile("../../docs/API_REFERENCE.md")
	if err != nil {
		t.Fatal(err)
	}
	for _, phrase := range [][]byte{
		[]byte("BRC-42"), []byte("BRC-43"), []byte("queue-specific key ID"),
		[]byte("never sign with an identity key"), []byte("HMAC-SHA-256"),
	} {
		if !bytes.Contains(raw, phrase) {
			t.Errorf("API reference is missing %q", phrase)
		}
	}
}

func TestDecodeQueueOwnerJSONRequiresEOF(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/queues/rotate", strings.NewReader(`{"id":"first"} {"id":"second"}`))
	w := httptest.NewRecorder()
	var dst queueIDRequest
	if decodeQueueOwnerJSON(w, req, &dst) {
		t.Fatal("accepted a second JSON value")
	}
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "ERR_INVALID_QUEUE_OPTION") {
		t.Fatalf("response = %d %s", w.Code, w.Body.String())
	}
}

func TestQueueOwnerRotationLimitGivesRetryTime(t *testing.T) {
	w := httptest.NewRecorder()
	s := &Server{}
	s.writeQueueOwnerError(w, &capbox.RotationLimitError{RetryAfter: 37 * time.Second})
	if w.Code != http.StatusTooManyRequests || w.Header().Get("Retry-After") != "37" {
		t.Fatalf("response = %d, Retry-After %q", w.Code, w.Header().Get("Retry-After"))
	}
	if body := w.Body.String(); !strings.Contains(body, "ERR_QUEUE_ROTATION_LIMIT") || !strings.Contains(body, "37 seconds") {
		t.Fatalf("body = %s", body)
	}
}
