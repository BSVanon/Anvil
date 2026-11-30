package v3engine

import (
	"bytes"
	"context"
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

	failing := countingLookup{LookupService: fakeLookup{err: errors.New("kvstore lookup: parse beef: boom")}, reg: reg}
	err := failing.OutputAdmittedByTopic(context.Background(), &engine.OutputAdmittedByTopic{Topic: "tm_kvstore"})
	if err == nil {
		t.Fatal("wrapper must propagate the lookup error")
	}
	s := reg.Snapshot()
	if s.Total != 1 || s.ByTopic["tm_kvstore"].Total != 1 {
		t.Fatalf("expected 1 recorded error for tm_kvstore, got %+v", s)
	}

	ok := countingLookup{LookupService: fakeLookup{err: nil}, reg: reg}
	if err := ok.OutputAdmittedByTopic(context.Background(), &engine.OutputAdmittedByTopic{Topic: "tm_kvstore"}); err != nil {
		t.Fatalf("success path should not error: %v", err)
	}
	if s := reg.Snapshot(); s.Total != 1 {
		t.Fatalf("a successful notify must record nothing; total should stay 1, got %d", s.Total)
	}
}

func TestSubmitLookupFailureLogsRawDetailOnce(t *testing.T) {
	eng, lookupDB := newTestEngine(t)
	if err := lookupDB.Close(); err != nil {
		t.Fatal(err)
	}
	health.Default.Reset()
	t.Cleanup(health.Default.Reset)

	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })

	tagged := buildUHRPTaggedBEEF(t, strings.Repeat("a", 64), "https://example.test/log", "text/plain", true)
	req := httptest.NewRequest(http.MethodPost, "/submit", bytes.NewReader(tagged.Beef))
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("x-topics", topics.UHRPTopicName)
	response := httptest.NewRecorder()
	NewHandlers(eng).Submit(response, req)
	if response.Code != http.StatusBadRequest {
		t.Fatalf("submit = %d %s", response.Code, response.Body.String())
	}
	if got := strings.Count(logs.String(), "overlay lookup indexing failed"); got != 1 {
		t.Fatalf("lookup warn records = %d, want 1: %s", got, logs.String())
	}
	if strings.Count(logs.String(), "leveldb: closed") != 1 {
		t.Fatalf("raw lookup detail was not logged exactly once: %s", logs.String())
	}
}
