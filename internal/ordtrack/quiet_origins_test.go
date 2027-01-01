package ordtrack

import (
	"errors"
	"testing"

	"github.com/BSVanon/Anvil/internal/content"
	"github.com/BSVanon/Anvil/internal/ordtrack/ordtracktest"
)

func TestWatchQuietOriginSkipsPublisher(t *testing.T) {
	h := newHarness(t)
	quiet, public := h.mint("quiet"), h.mint("public")
	quietOrigin, publicOrigin := op(quiet, 0), op(public, 0)
	h.track(quietOrigin, publicOrigin)
	h.tr.SetPublicOrigins([]string{publicOrigin})
	if _, err := h.tr.ResolveVersionAt(quietOrigin, -1); !errors.Is(err, content.ErrNotTracked) {
		t.Fatalf("restored history was public before admission: %v", err)
	}
	h.tr.SetPublicOrigins([]string{quietOrigin, publicOrigin})
	h.tr.cfg.Quiet = func(origin string) bool { return origin == quietOrigin }
	quietMove := h.move(quiet, 0, h.inscribed("quiet next"))
	publicMove := h.move(public, 0, h.inscribed("public next"))
	h.tr.NoteBroadcast(quietMove, ordtracktest.AtomicBEEF(t, quietMove))
	h.observe(quietMove)
	got, err := h.tr.ResolveWatchedVersionAt(t.Context(), quietOrigin, -1)
	if err != nil || got.ContentOutpoint != op(quietMove, 0) {
		t.Fatalf("watch could not read the verified tip: %+v, %v", got, err)
	}
	if _, err := h.tr.ResolveVersionAt(op(quietMove, 0), 0); !errors.Is(err, content.ErrNotTracked) {
		t.Fatalf("public resolver exposed the watched tip locator: %v", err)
	}
	if envs := h.envelopes(); len(envs) != 0 {
		t.Fatal("quiet tip reached the shared envelope publisher")
	}
	h.tr.NoteBroadcast(publicMove, ordtracktest.AtomicBEEF(t, publicMove))
	h.observe(publicMove)
	if envs := h.envelopes(); len(envs) != 1 {
		t.Fatalf("public tip should reach the publisher once, got %d", len(envs))
	}
}
