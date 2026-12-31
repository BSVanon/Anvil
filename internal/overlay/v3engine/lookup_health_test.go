package v3engine

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/health"
	"github.com/BSVanon/Anvil/internal/overlay/topics"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
)

// fakeLookup implements just enough of engine.LookupService for the wrapper
// test — only OutputAdmittedByTopic is exercised.
type fakeLookup struct {
	engine.LookupService // nil embedded; other methods are never called here
	err                  error
}

func (f fakeLookup) OutputAdmittedByTopic(_ context.Context, _ *engine.OutputAdmittedByTopic) error {
	return f.err
}

// A lookup-notify failure must be recorded in the health registry (keyed by
// topic) and still propagate; a success must record nothing. This is the
// mechanism that turns a silent indexing failure (the V1-BEEF bug) into
// something /status + `anvil doctor` surface.
func TestCountingLookupRecordsErrors(t *testing.T) {
	reg := health.New()

	failing := countingLookup{inner: fakeLookup{err: errors.New("kvstore lookup: parse beef: boom")}, reg: reg}
	err := failing.OutputAdmittedByTopic(context.Background(), &engine.OutputAdmittedByTopic{Topic: "tm_kvstore"})
	if err == nil {
		t.Fatal("wrapper must propagate the lookup error")
	}
	s := reg.Snapshot()
	if s.Total != 1 || s.ByTopic["tm_kvstore"].Total != 1 {
		t.Fatalf("expected 1 recorded error for tm_kvstore, got %+v", s)
	}

	ok := countingLookup{inner: fakeLookup{err: nil}, reg: reg}
	if err := ok.OutputAdmittedByTopic(context.Background(), &engine.OutputAdmittedByTopic{Topic: "tm_kvstore"}); err != nil {
		t.Fatalf("success path should not error: %v", err)
	}
	if s := reg.Snapshot(); s.Total != 1 {
		t.Fatalf("a successful notify must record nothing; total should stay 1, got %d", s.Total)
	}
}

func TestSubmitLookupFailureWarnsOnceWithErrorClassOnly(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })

	eng, lookupDB := newTestEngineWithSplitLookup(t)
	if err := lookupDB.Close(); err != nil {
		t.Fatal(err)
	}
	health.Default.Reset()
	t.Cleanup(health.Default.Reset)

	tagged := buildUHRPTaggedBEEF(t, strings.Repeat("a", 64), "https://example.test/log", "text/plain", true)
	req := httptest.NewRequest(http.MethodPost, "/submit", bytes.NewReader(tagged.Beef))
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("x-topics", topics.UHRPTopicName)
	response := httptest.NewRecorder()
	NewHandlers(eng).Submit(response, req)
	if response.Code != http.StatusBadRequest {
		t.Fatalf("submit = %d %s", response.Code, response.Body.String())
	}
	if strings.Contains(logs.String(), "leveldb: closed") {
		t.Fatalf("raw lookup error reached the log: %s", logs.String())
	}
	count := 0
	scanner := bufio.NewScanner(&logs)
	for scanner.Scan() {
		var record struct {
			Message    string `json:"msg"`
			Level      string `json:"level"`
			ErrorClass string `json:"error_class"`
		}
		if err := json.Unmarshal(scanner.Bytes(), &record); err != nil {
			t.Fatal(err)
		}
		if record.Message == "overlay lookup indexing failed" {
			count++
			// The closed lookup DB is a storage read failure: spec Revision 3.3 T1 classes it storage_read.
			if record.Level != "WARN" || record.ErrorClass != "storage_read" {
				t.Errorf("lookup failure record = %s, want WARN with error_class storage_read", scanner.Bytes())
			}
		}
	}
	if err := scanner.Err(); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("lookup failure records = %d, want 1", count)
	}
}
