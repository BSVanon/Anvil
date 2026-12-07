package goodneighbour

import "context"

type fatalKey struct{}

// WithFatal marks records logged with ctx as the last line before the process
// exits. The repeat handler never suppresses such a record.
func WithFatal(ctx context.Context) context.Context {
	return context.WithValue(ctx, fatalKey{}, true)
}

func isFatal(ctx context.Context) bool {
	v, _ := ctx.Value(fatalKey{}).(bool)
	return v
}

// FlushSummaries emits a "suppressed N" summary for every suppression not yet
// summarised, including the current minute's. Call it before the process exits.
func (h *RepeatHandler) FlushSummaries(ctx context.Context) {
	now := h.now().UTC()
	var out []repeatSummary
	h.state.mu.Lock()
	for key, entry := range h.state.lines {
		for i := range entry.minutes {
			bucket := &entry.minutes[i]
			if bucket.suppressed > 0 && !bucket.summaryFlushed {
				out = append(out, repeatSummary{level: key.level, count: bucket.suppressed})
				bucket.summaryFlushed = true
			}
		}
	}
	h.state.mu.Unlock()
	h.emitSummaries(ctx, now, out)
}
