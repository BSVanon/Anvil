package ordtrack

import (
	"bytes"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/spendwatch"
)

func TestTrackedOriginWatchCapacityLogsClassWithoutOutpoint(t *testing.T) {
	h := newHarness(t)
	origin := op(h.mint("origin"), 0)
	h.track(origin)
	h.wantTip(origin, origin)
	h.tr.SetTracked(nil)

	watch := spendwatch.New(spendwatch.Config{MaxWatched: 1, Logger: discard})
	if err := watch.Watch(op(h.mint("occupies capacity"), 0), "fixture"); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&out, nil))
	check := func(t *testing.T) {
		t.Helper()
		line := out.String()
		if strings.Contains(line, origin) || !strings.Contains(line, "cannot watch a tracked tip") ||
			!strings.Contains(line, "error_class=other") || watch.Len() != 1 {
			t.Errorf("watch capacity diagnostic: %q, watched %d", line, watch.Len())
		}
	}

	t.Run("re-add", func(t *testing.T) {
		h.tr.watch = watch
		h.tr.log = logger
		h.tr.SetTracked([]string{origin})
		check(t)
	})
	if err := h.tr.Close(); err != nil {
		t.Fatal(err)
	}
	t.Run("restore", func(t *testing.T) {
		out.Reset()
		tr, err := New(Config{
			Path: filepath.Join(h.dir, "ordtrack"), Source: h.src, Chain: h.chain,
			Watcher: watch, Publish: h.publish, SigningKey: h.key, Logger: logger,
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = tr.Close() })
		check(t)
	})
}
