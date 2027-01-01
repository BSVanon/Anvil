package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/content"
	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/BSVanon/Anvil/internal/gateway"
	"github.com/BSVanon/Anvil/internal/ordtrack"
	"github.com/BSVanon/Anvil/internal/ordtrack/ordtracktest"
	"github.com/BSVanon/Anvil/internal/sitewatch"
)

func TestWatchPublicScopeFollowerAndQuietStream(t *testing.T) {
	n := newTrackingNode(t)
	watched, public := n.mint("watched"), n.mint("published")
	origin, publicOrigin := op(watched, 0), op(public, 0)
	const host = "watch.example"
	n.cfg.Ops.WatchSites = []config.WatchSiteConfig{{Name: host, Origin: origin}}
	n.cfg.Content.Serve = config.ContentServeScoped
	n.cfg.Content.MaxTrackedOrigins = 1
	tr, _ := n.start()
	if tr == nil {
		t.Fatal("watch-only configuration did not start tracking")
	}
	latest := func() content.VersionLocation {
		v, _ := tr.ResolveWatchedVersionAt(t.Context(), origin, -1)
		return v
	}
	waitFor(t, "the watch-only origin", func() bool { return latest().Outpoint == origin })

	path := filepath.Join(t.TempDir(), "sites.conf")
	if err := os.WriteFile(path, []byte("origin "+publicOrigin+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	index := wireContentServe(t.Context(), n.cfg, n.srv, quietLogger, tr)
	allow := gateway.NewAllowlist(path, "", quietLogger)
	allow.Reload()
	follower := &policyFollower{set: followSet(tr, index, nil, func() []string { return watchedOrigins(n.cfg.Ops) }),
		allow: allow, policy: gateway.NewPolicy(allow, gateway.NewResolver(gateway.ResolverConfig{})), max: 1}
	if !follower.step(t.Context(), time.Now()) {
		t.Fatal("follower did not refresh")
	}
	if _, err := tr.ResolveWatchedVersionAt(t.Context(), origin, -1); !errors.Is(err, content.ErrNotTracked) {
		t.Fatalf("cap did not cut the watched origin: %v", err)
	}
	store, err := sitewatch.Open(t.TempDir(), sitewatch.Config{Sites: map[string]sitewatch.SiteConfig{host: {Origin: origin}}})
	if err != nil {
		t.Fatal(err)
	}
	runner := sitewatch.NewRunner(store, sitewatch.RunnerConfig{Resolve: tr.ResolveWatchedVersionAt})
	runner.Pass(t.Context())
	if row := runner.DoctorResults()[0]; row.Status != doctor.StatusSkipped || row.Code != "not_tracked" {
		t.Fatalf("cap reported as %+v", row)
	}

	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	when := time.Now().Add(time.Second)
	if err := os.Chtimes(path, when, when); err != nil {
		t.Fatal(err)
	}
	allow.Reload()
	follower.step(t.Context(), when)
	waitFor(t, "tracker to restore watch and scope to withdraw public origin", func() bool {
		return latest().Outpoint == origin && !index.Has(publicOrigin)
	})
	if index.Has(origin) {
		t.Fatal("scope included a watch-only origin")
	}
	for _, suffix := range []string{"", "?seq=-1"} {
		if rec := n.do(http.MethodGet, "/content/"+origin+suffix, nil, nil); rec.Code != http.StatusNotFound {
			t.Fatalf("watch-only content exposed with suffix %q: %d", suffix, rec.Code)
		}
	}

	server := httptest.NewServer(n.srv.Handler())
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+"/data/subscribe?topic="+ordtrack.TipTopic, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("subscription returned %d", resp.StatusCode)
	}

	next := n.move(watched, 0, n.inscribed("new watched version"))
	if rec := n.do(http.MethodPost, "/broadcast", ordtracktest.AtomicBEEF(t, next),
		map[string]string{"Content-Type": "application/octet-stream", "X-Anvil-Auth": "test-token"}); rec.Code != http.StatusOK {
		t.Fatalf("operator broadcast: %d", rec.Code)
	}
	waitFor(t, "private watcher to follow the new tip", func() bool { return latest().Outpoint == op(next, 0) })
	// A positive-control event follows the private tip through the stream.
	control := &envelope.Envelope{Type: "data", Topic: ordtrack.TipTopic, Payload: "watch-stream-control",
		Timestamp: time.Now().Unix(), TTL: 60}
	control.Sign(n.key)
	n.srv.NotifyEnvelope(control)
	sse := bufio.NewScanner(resp.Body)
	delivered := false
	for sse.Scan() {
		if strings.Contains(sse.Text(), origin) || strings.Contains(sse.Text(), op(next, 0)) {
			t.Fatal("watch-only tip reached /data/subscribe")
		}
		if strings.Contains(sse.Text(), "watch-stream-control") {
			delivered = true
			break
		}
	}
	if !delivered {
		t.Fatalf("subscription did not receive control event: %v", sse.Err())
	}
	envs, err := n.envs.QueryByTopic(ordtrack.TipTopic, 10)
	if err != nil || len(envs) != 0 {
		t.Fatalf("tip envelope store count = %d, err = %v", len(envs), err)
	}
}

func TestWatchBootOffByDefault(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		t.Run(fmt.Sprintf("enabled_%t", enabled), func(t *testing.T) {
			node := newBootNode(t, "watch", "")
			origin := fmt.Sprintf("%064x_0", 17)
			const host = "watch.example"
			node.rewriteConfig(t, func(body string) string {
				body = replaceConfigValue(t, body, "bsv", "nodes", `["127.0.0.1:1"]`)
				body = setOrInsertConfigValue(t, body, "bsv", "default_seeds", "false")
				body = setOrInsertConfigValue(t, body, "bsv", "header_fallback_disabled", "true")
				body = setOrInsertConfigValue(t, body, "upgrade", "discovery", `"chain"`)
				body = setOrInsertConfigValue(t, body, "net", "proxy", `"socks5h://127.0.0.1:1"`)
				return replaceConfigValue(t, body, "net", "proxy_mode", `"all"`)
			})
			if enabled {
				node.rewriteConfig(t, func(body string) string {
					value := fmt.Sprintf(`[{name=%q,addrs=["127.0.0.1"],origin=%q}]`, host, origin)
					return setOrInsertConfigValue(t, body, "ops", "watch_sites", value)
				})
			}
			mustAcceptanceConfig(t, node.configPath)
			node.start(t)
			node.waitForReady(t)
			doctorBody := acceptanceGET(t, node, "/admin/doctor", node.authToken)
			var report doctor.Report
			if err := json.Unmarshal([]byte(doctorBody), &report); err != nil {
				t.Fatal(err)
			}
			found := false
			for _, row := range report.Results {
				if row.ID == "watch.site_version" {
					found = true
					if row.Fields["host"] != host || row.Status != doctor.StatusSkipped || row.Code != "tracker_error" {
						t.Fatalf("wrong watch doctor row: %+v", row)
					}
				}
			}
			if found != enabled {
				t.Fatalf("watch doctor row present = %t, want %t", found, enabled)
			}
			if _, err := os.Stat(filepath.Join(node.dataDir, "ordtrack")); (err == nil) != enabled {
				t.Fatalf("tracking on disk with enabled %t: %v", enabled, err)
			}
			if !enabled {
				if _, err := os.Stat(filepath.Join(node.dataDir, "sitewatch")); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("default node created watch state: %v", err)
				}
			}
			for _, route := range []string{"/status", "/stats", "/mesh/status"} {
				body := acceptanceGET(t, node, route, "")
				if strings.Contains(body, host) || strings.Contains(body, origin) || strings.Contains(body, "watch.site_version") {
					t.Fatalf("public route %s exposed watch data", route)
				}
			}
			node.stop(t)
		})
	}
}
