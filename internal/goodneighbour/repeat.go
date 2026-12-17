package goodneighbour

import (
	"context"
	"fmt"
	"log/slog"
	"regexp"
	"sort"
	"sync"
	"time"
)

const maxTemplates = 256

var (
	quotedTemplateValue = regexp.MustCompile(`"(?:\\.|[^"\\])*"`)
	hexTemplateValue    = regexp.MustCompile(`(?i)\b(?:0x)?[0-9a-f]{8,}\b`)
	digitTemplateValue  = regexp.MustCompile(`[0-9]+`)
)

// RepeatedLine is safe operator-facing repeat information. Template is a
// normalised record message; it never contains attributes or embedded values.
type RepeatedLine struct {
	Level    string `json:"level,omitempty"`
	Template string `json:"template"`
	Count    int    `json:"count"`
}

type repeatKey struct {
	level    slog.Level
	template string
}

type repeatBucket struct {
	minute         int64
	count          int
	suppressed     int
	summaryFlushed bool
}

type repeatEntry struct {
	minutes [60]repeatBucket
}

// RepeatHandler suppresses excess records sharing the same level and
// normalised template. Summaries bypass this handler to avoid recursion.
type RepeatHandler struct {
	next        slog.Handler
	limit       int
	now         func() time.Time
	state       *repeatState
	recordLevel func(slog.Record) slog.Level
}

type repeatState struct {
	mu            sync.Mutex
	lines         map[repeatKey]*repeatEntry
	timer         *time.Timer
	timerDeadline time.Time
}

type repeatSummary struct {
	level slog.Level
	count int
}

// NewRepeatHandler returns an slog handler that retains only a bounded set of
// templates. A non-positive limit uses the safe default of 20 per minute.
func NewRepeatHandler(next slog.Handler, limit int) *RepeatHandler {
	if limit <= 0 {
		limit = 20
	}
	return &RepeatHandler{next: next, limit: limit, now: time.Now, state: &repeatState{lines: make(map[repeatKey]*repeatEntry)}}
}

func (h *RepeatHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.next.Enabled(ctx, level)
}

// WithRecordLevel sets the level used for both the record and its repeat summary.
func (h *RepeatHandler) WithRecordLevel(level func(slog.Record) slog.Level) *RepeatHandler {
	clone := h.clone(h.next)
	clone.recordLevel = level
	return clone
}

func (h *RepeatHandler) Handle(ctx context.Context, r slog.Record) error {
	if h.recordLevel != nil {
		r.Level = h.recordLevel(r)
	}
	now := h.now().UTC()
	key := repeatKey{level: r.Level, template: normalizeTemplate(r.Message)}
	h.state.mu.Lock()
	if h.state.timer != nil && !now.Before(h.state.timerDeadline) {
		h.state.timer.Stop()
		h.state.timer = nil
	}
	summaries := h.collectExpiredLocked(now)
	e := h.entryLocked(key, now)
	minute := now.Unix() / 60
	bucket := &e.minutes[int(minute%int64(len(e.minutes)))]
	if bucket.minute != minute {
		*bucket = repeatBucket{minute: minute}
	}
	bucket.count++
	suppress := bucket.count > h.limit && !isFatal(ctx)
	if suppress {
		bucket.suppressed++
		h.scheduleFlushLocked(now)
	}
	h.state.mu.Unlock()
	h.emitSummaries(ctx, now, summaries)
	if suppress {
		return nil
	}
	return h.next.Handle(ctx, r)
}

// ObserveStandard records a standard-library log line.
func (h *RepeatHandler) ObserveStandard(ctx context.Context, line string) error {
	return h.Handle(ctx, slog.NewRecord(h.now(), slog.LevelInfo, line, 0))
}

// overflowTemplate is the shared counting key for templates that arrive while
// every slot is live; it keeps a flood of new keys counted and suppressed.
const overflowTemplate = "(other repeated templates)"

func (h *RepeatHandler) entryLocked(key repeatKey, now time.Time) *repeatEntry {
	if e := h.state.lines[key]; e != nil {
		return e
	}
	if len(h.state.lines) >= maxTemplates {
		h.evictIdleLocked(now)
	}
	if len(h.state.lines) >= maxTemplates {
		key = repeatKey{level: key.level, template: overflowTemplate}
		if e := h.state.lines[key]; e != nil {
			return e
		}
	}
	e := &repeatEntry{}
	h.state.lines[key] = e
	return e
}

// evictIdleLocked drops entries with no activity in the rolling hour, so the
// table can never fill up for good. Entries holding an unflushed summary stay.
func (h *RepeatHandler) evictIdleLocked(now time.Time) {
	oldest := now.Unix()/60 - 59
	for key, entry := range h.state.lines {
		live := false
		for _, bucket := range entry.minutes {
			if bucket.count > 0 && (bucket.minute >= oldest || (bucket.suppressed > 0 && !bucket.summaryFlushed)) {
				live = true
				break
			}
		}
		if !live {
			delete(h.state.lines, key)
		}
	}
}

func (h *RepeatHandler) scheduleFlushLocked(now time.Time) {
	deadline := now.Truncate(time.Minute).Add(time.Minute)
	if h.state.timer != nil {
		return
	}
	h.state.timerDeadline = deadline
	h.state.timer = time.AfterFunc(deadline.Sub(now), func() {
		h.flushDeadline(deadline)
	})
}

func (h *RepeatHandler) flushDeadline(deadline time.Time) {
	now := h.now().UTC()
	h.state.mu.Lock()
	if !h.state.timerDeadline.Equal(deadline) {
		h.state.mu.Unlock()
		return
	}
	h.state.timer = nil
	summaries := h.collectExpiredLocked(now)
	h.evictIdleLocked(now)
	h.state.mu.Unlock()
	h.emitSummaries(context.Background(), now, summaries)
}

func (h *RepeatHandler) collectExpiredLocked(now time.Time) []repeatSummary {
	current := now.Unix() / 60
	var out []repeatSummary
	for key, entry := range h.state.lines {
		for i := range entry.minutes {
			bucket := &entry.minutes[i]
			if bucket.minute < current && bucket.suppressed > 0 && !bucket.summaryFlushed {
				out = append(out, repeatSummary{level: key.level, count: bucket.suppressed})
				bucket.summaryFlushed = true
			}
		}
	}
	return out
}

func (h *RepeatHandler) emitSummaries(ctx context.Context, now time.Time, summaries []repeatSummary) {
	for _, summary := range summaries {
		record := slog.NewRecord(now, summary.level, fmt.Sprintf("suppressed %d similar lines", summary.count), 0)
		_ = h.next.Handle(ctx, record)
	}
}

func (h *RepeatHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return h.clone(h.next.WithAttrs(attrs))
}

func (h *RepeatHandler) WithGroup(name string) slog.Handler { return h.clone(h.next.WithGroup(name)) }

func (h *RepeatHandler) clone(next slog.Handler) *RepeatHandler {
	clone := *h
	clone.next = next
	return &clone
}

// Top returns the ten most frequent templates in the rolling last 60 minutes.
// A template must have been seen at least twice to appear.
func (h *RepeatHandler) Top() []RepeatedLine {
	h.state.mu.Lock()
	defer h.state.mu.Unlock()
	current := h.now().UTC().Unix() / 60
	oldest := current - 59
	out := make([]RepeatedLine, 0, len(h.state.lines))
	for key, entry := range h.state.lines {
		count := 0
		for _, bucket := range entry.minutes {
			if bucket.minute >= oldest && bucket.minute <= current {
				count += bucket.count
			}
		}
		if count >= 2 {
			out = append(out, RepeatedLine{Level: key.level.String(), Template: key.template, Count: count})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		if out[i].Template != out[j].Template {
			return out[i].Template < out[j].Template
		}
		return out[i].Level < out[j].Level
	})
	if len(out) > 10 {
		out = out[:10]
	}
	return out
}

// Suppressed reports whether any line was suppressed in the rolling hour.
func (h *RepeatHandler) Suppressed() bool {
	h.state.mu.Lock()
	defer h.state.mu.Unlock()
	current := h.now().UTC().Unix() / 60
	oldest := current - 59
	for _, entry := range h.state.lines {
		for _, bucket := range entry.minutes {
			if bucket.minute >= oldest && bucket.minute <= current && bucket.suppressed > 0 {
				return true
			}
		}
	}
	return false
}

func normalizeTemplate(message string) string {
	message = quotedTemplateValue.ReplaceAllString(message, `"?"`)
	message = hexTemplateValue.ReplaceAllString(message, "?")
	return digitTemplateValue.ReplaceAllString(message, "?")
}
