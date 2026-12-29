package goodneighbour

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestRepeatHandlerSuppressesAndListsTemplate(t *testing.T) {
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	var buf bytes.Buffer
	h := NewRepeatHandler(slog.NewTextHandler(&buf, nil), 2)
	h.now = func() time.Time { return now }
	l := slog.New(h)
	l.Info("peer failed", "address", "private.example")
	l.Info("peer failed", "address", "private.example")
	l.Info("peer failed", "address", "private.example")
	now = now.Add(time.Minute)
	l.Info("peer failed")
	if !strings.Contains(buf.String(), "suppressed 1 similar lines") {
		t.Fatal("missing suppression summary")
	}
	top := h.Top()
	if len(top) == 0 || top[0].Template != "peer failed" {
		t.Fatalf("top = %#v", top)
	}
	if strings.Contains(top[0].Template, "private") {
		t.Fatal("attribute leaked into template")
	}
	_ = context.Background()
}

func TestRepeatHandlerFlushesSummaryWhenMinuteEnds(t *testing.T) {
	now := time.Date(2026, 12, 4, 12, 0, 10, 0, time.UTC)
	var buf bytes.Buffer
	h := NewRepeatHandler(slog.NewTextHandler(&buf, nil), 1)
	h.now = func() time.Time { return now }
	logger := slog.New(h)
	logger.Info("burst")
	logger.Info("burst")

	deadline := now.Truncate(time.Minute).Add(time.Minute)
	now = deadline
	h.state.mu.Lock()
	if h.state.timer != nil {
		h.state.timer.Stop()
	}
	h.state.mu.Unlock()
	h.flushDeadline(deadline)
	if got := strings.Count(buf.String(), "suppressed 1 similar lines"); got != 1 {
		t.Fatalf("summary count=%d, want 1: %s", got, buf.String())
	}
}

func TestRepeatHandlerKeysByLevelAndNormalisedTemplate(t *testing.T) {
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	var buf bytes.Buffer
	h := NewRepeatHandler(slog.NewTextHandler(&buf, nil), 1)
	h.now = func() time.Time { return now }
	logger := slog.New(h)
	logger.Info(`job 123 tx abcdef1234 says "first"`)
	logger.Info(`job 456 tx deadbeef99 says "second"`)
	logger.Error(`job 789 tx 0123456789 says "third"`)

	if got := strings.Count(buf.String(), "msg=\"job "); got != 2 {
		t.Fatalf("written same-template lines=%d, want info and error: %s", got, buf.String())
	}
	top := h.Top()
	if len(top) != 1 || top[0].Level != "INFO" || top[0].Template != `job ? tx ? says "?"` || top[0].Count != 2 {
		t.Fatalf("normalised top = %#v", top)
	}
}

func TestRepeatHandlerUsesRollingSixtyMinuteView(t *testing.T) {
	now := time.Date(2026, 12, 4, 12, 59, 0, 0, time.UTC)
	h := NewRepeatHandler(slog.NewTextHandler(&bytes.Buffer{}, nil), 20)
	h.now = func() time.Time { return now }
	logger := slog.New(h)
	logger.Info("near boundary")
	logger.Info("near boundary")
	now = now.Add(time.Minute)
	if top := h.Top(); len(top) != 1 || top[0].Count != 2 {
		t.Fatalf("line disappeared at clock-hour boundary: %#v", top)
	}
	now = now.Add(59 * time.Minute)
	if top := h.Top(); len(top) != 0 {
		t.Fatalf("line older than rolling hour remains: %#v", top)
	}
}

func TestStandardLogUsesSharedTemplateNormalisation(t *testing.T) {
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	h := NewRepeatHandler(slog.NewTextHandler(&bytes.Buffer{}, nil), 20)
	h.now = func() time.Time { return now }
	_ = LogStandard(h, `retry 123 abcdef123456 "first"`)
	_ = LogStandard(h, `retry 456 deadbeef9999 "second"`)
	top := h.Top()
	if len(top) != 1 || top[0].Template != `retry ? ? "?"` || top[0].Count != 2 {
		t.Fatalf("standard-log top = %#v", top)
	}
}

func TestRepeatTopOmitsUniqueTemplatesAndSuppressionExpires(t *testing.T) {
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	h := NewRepeatHandler(slog.NewTextHandler(&bytes.Buffer{}, nil), 1)
	h.now = func() time.Time { return now }
	logger := slog.New(h)
	logger.Info("unique")
	if top := h.Top(); len(top) != 0 {
		t.Fatalf("unique template listed: %#v", top)
	}
	logger.Info("repeated")
	logger.Info("repeated")
	if !h.Suppressed() {
		t.Fatal("suppression was not reported")
	}
	now = now.Add(60 * time.Minute)
	if h.Suppressed() {
		t.Fatal("suppression did not expire from rolling hour")
	}
}

func distinctTemplate(i int) string {
	return "template " + strings.Repeat("x", i/26) + string(rune('a'+i%26))
}

func TestRepeatTableEvictsIdleEntriesAndSuppressesNewFlood(t *testing.T) {
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	var buf bytes.Buffer
	h := NewRepeatHandler(slog.NewTextHandler(&buf, nil), 2)
	h.now = func() time.Time { return now }
	logger := slog.New(h)
	for i := 0; i < maxTemplates; i++ {
		logger.Info(distinctTemplate(i))
	}
	now = now.Add(61 * time.Minute)
	buf.Reset()
	for i := 0; i < 10; i++ {
		logger.Info("fresh flood")
	}
	if got := strings.Count(buf.String(), "fresh flood"); got != 2 {
		t.Fatalf("passed %d flood lines, want 2: %s", got, buf.String())
	}
	if !h.Suppressed() {
		t.Fatal("new flood was not counted as suppressed")
	}
	if top := h.Top(); len(top) != 1 || top[0].Template != "fresh flood" || top[0].Count != 10 {
		t.Fatalf("top = %#v", top)
	}
}

func TestRepeatFullLiveTableCountsNewKeysInOverflowEntry(t *testing.T) {
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	var buf bytes.Buffer
	h := NewRepeatHandler(slog.NewTextHandler(&buf, nil), 2)
	h.now = func() time.Time { return now }
	logger := slog.New(h)
	for i := 0; i < maxTemplates; i++ {
		logger.Info(distinctTemplate(i))
	}
	buf.Reset()
	for i := 0; i < 10; i++ {
		logger.Info(distinctTemplate(maxTemplates + i))
	}
	if got := strings.Count(buf.String(), "template"); got != 2 {
		t.Fatalf("passed %d overflow lines, want 2: %s", got, buf.String())
	}
	if !h.Suppressed() {
		t.Fatal("overflow lines were not counted")
	}
}

func TestRepeatTableBoundsRetainedText(t *testing.T) {
	h := NewRepeatHandler(slog.NewTextHandler(io.Discard, nil), 20)
	h.now = func() time.Time { return time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC) }
	logger := slog.New(h)
	message := strings.Repeat("a", 1<<20) + "!"
	for range 2 {
		logger.Info(message + "x")
		logger.Info(message + "y")
	}
	if key := reflect.TypeFor[repeatKey](); key.Size() > 64 || !key.Comparable() {
		t.Errorf("repeat key is not fixed size: %v", key)
	} else {
		for i := range key.NumField() {
			field := key.Field(i)
			if field.Type.Kind() == reflect.String {
				t.Errorf("repeat key retains a string in %s", field.Name)
			}
		}
	}
	top := h.Top()
	if len(top) != 2 {
		t.Fatalf("wanted two keys for messages differing after 1 MiB, got %d", len(top))
	}
	for _, line := range top {
		if len(line.Template) > 1024 || line.Count != 2 {
			t.Errorf("retained display length=%d, count=%d", len(line.Template), line.Count)
		}
	}
}

func TestRepeatTableBucketsCustomLevels(t *testing.T) {
	h := NewRepeatHandler(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.Level(-1000)}), 20)
	h.now = func() time.Time { return time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC) }
	logger := slog.New(h)
	for i := range maxTemplates {
		logger.Info(distinctTemplate(i))
	}
	for level := slog.Level(-50); level < 50; level++ {
		logger.Log(t.Context(), level, "overflow message")
	}
	if got := len(h.state.lines); got != maxTemplates+4 {
		t.Fatalf("got %d keys, want %d ordinary and four overflow keys", got, maxTemplates)
	}
	for key := range h.state.lines {
		switch key.level {
		case slog.LevelDebug, slog.LevelInfo, slog.LevelWarn, slog.LevelError:
		default:
			t.Errorf("unexpected repeat level %v", key.level)
		}
	}
}
