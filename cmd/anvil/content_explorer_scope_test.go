package main

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/api"
	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/ordtrack/ordtracktest"
)

func TestScopedNodeServesExplorerOriginAndNothingOutsideItsScope(t *testing.T) {
	n := newContentNode(t)
	origin := n.inscribe("text/plain", "explorer")
	outside := n.inscribe("text/plain", "outside")
	cfg, err := config.Parse([]byte("[api]\nexplorer_origin = \"" + origin + "\"\n[content]\nserve = \"scoped\"\n"))
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Content.AllowOrigins) != 1 || cfg.Content.AllowOrigins[0] != origin {
		t.Fatalf("explorer origin was not added to scoped allow_origins: %v", cfg.Content.AllowOrigins)
	}
	n.cfg = cfg
	n.srv = api.NewServer(api.ServerConfig{ExplorerOrigin: cfg.API.ExplorerOrigin, P2PTxSource: n.src, Logger: quietLogger})
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	index := wireContentServe(ctx, n.cfg, n.srv, quietLogger, nil)
	n.release()
	h := n.srv.Handler()
	redirect := serve(h, "/explorer")
	if redirect.Code != http.StatusFound || redirect.Header().Get("Location") != "/content/"+origin {
		t.Fatalf("/explorer = %d to %q, want 302 to %q", redirect.Code, redirect.Header().Get("Location"), "/content/"+origin)
	}
	waitFor(t, "the explorer origin scope", func() bool { return index.Has(origin) })
	if rec := serve(h, redirect.Header().Get("Location")); rec.Code != http.StatusOK || rec.Body.String() != "explorer" {
		t.Fatalf("explorer content = %d %q", rec.Code, rec.Body.String())
	}
	if rec := serve(h, "/content/"+outside); rec.Code != http.StatusNotFound {
		t.Fatalf("outside scoped origin = %d, want 404", rec.Code)
	}
}

func TestScopedContentPicksUpAnInPlaceSiteUpdate(t *testing.T) {
	n := newTrackingNode(t)
	file := n.mint("linked file")
	home := n.mint("old home")
	n.cfg.Content.Serve = config.ContentServeScoped
	n.cfg.Content.AllowOrigins = []string{op(home, 0)}
	n.cfg.Content.TrackOrigins = []string{op(home, 0)}
	tracker, _ := n.start()
	waitFor(t, "the home origin to be tracked", tracker.Active)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	index := wireContentServe(ctx, n.cfg, n.srv, quietLogger, tracker)
	waitFor(t, "the initial home scope", func() bool { return index.Has(op(home, 0)) })

	newHome := n.move(home, 0, ordtracktest.Out{Sats: 1, Script: n.w.Inscription("text/html", []byte(`<img src="/content/`+op(file, 0)+`">`))})
	pickupStarted := time.Now()
	if rec := n.do(http.MethodPost, "/broadcast", ordtracktest.AtomicBEEF(t, newHome), map[string]string{"Content-Type": "application/octet-stream"}); rec.Code != http.StatusOK {
		t.Fatalf("credential-free home update = %d %s", rec.Code, rec.Body.String())
	}
	h := n.srv.Handler()
	waitForContentScope(t, "the updated home scope", func() bool {
		return serve(h, "/content/"+op(newHome, 0)).Code == http.StatusOK && serve(h, "/content/"+op(file, 0)).Code == http.StatusOK
	})
	t.Logf("scoped site update pickup delay: %s", time.Since(pickupStarted))
}

// contentScopePickupDeadline covers the scope index's 30-second version poll
// (docs/operator/content-serving.md) twice, plus scan time under a loaded race
// run. A single poll plus five seconds timed out under load.
const contentScopePickupDeadline = 75 * time.Second

func waitForContentScope(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(contentScopePickupDeadline); !cond(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}
