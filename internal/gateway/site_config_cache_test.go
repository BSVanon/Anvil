package gateway

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/sitesfile"
)

type configTestFetcher func(context.Context, string, int) ([]byte, string, error)

func (f configTestFetcher) Inscription(ctx context.Context, txid string, vout int) ([]byte, string, error) {
	return f(ctx, txid, vout)
}

func TestGatewaySiteConfigRootSeqMapOnly(t *testing.T) {
	f := newConfigSiteFixture()
	for _, query := range []string{"seq=1", "seq=-1", "a=1&seq=2"} {
		t.Run(query, func(t *testing.T) {
			sh := f.handler(t, "domain "+configTestHost, nil)
			legacy := f.siteMapFixture.handler(t, "domain "+configTestHost)
			path := "/?" + query
			want := configRequest(legacy, configTestHost, path, "")
			clear(f.g.calls)
			got := configRequest(sh, configTestHost, path, "")
			requireSameSiteResponse(t, got, want)
			if got.Code != 404 || len(f.g.calls) != 1 || f.g.calls[f.mapOut] != 1 {
				t.Fatalf("root refusal = %d, fetches %v, want only one map fetch", got.Code, f.g.calls)
			}
			served := configRequest(sh, configTestHost, "/", "")
			if served.Code != 200 || f.g.calls[f.config] != 1 {
				t.Fatalf("normal root = %d, fetches %v", served.Code, f.g.calls)
			}
			requireConfigHeaders(t, served.Result().Header, true, true)
		})
	}
}

func TestGatewaySiteConfigFetchFailure(t *testing.T) {
	f := newConfigSiteFixture()
	const sentinel = "private-upstream-sentinel"
	var logs bytes.Buffer
	var configCalls atomic.Int32
	configTxID, _, _ := splitOutpoint(f.config)
	sh := f.handler(t, "domain "+configTestHost, func(cfg *SiteHandlerConfig) {
		cfg.Logger = slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.Level(-128)}))
		cfg.Content = configTestFetcher(func(ctx context.Context, txid string, vout int) ([]byte, string, error) {
			if txid == configTxID && configCalls.Add(1) == 1 {
				return nil, "", errors.New(sentinel)
			}
			return f.g.Inscription(ctx, txid, vout)
		})
	})
	got := configRequest(sh, configTestHost, "/assets/site.css", "")
	if got.Code != 502 || got.Body.String() != "site config unavailable\n" || got.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("config failure = %d %v %q", got.Code, got.Header(), got.Body)
	}
	requireConfigHeaders(t, got.Result().Header, false, true)
	requireNoMapIDs(t, got)
	if strings.Contains(logs.String(), sentinel) || strings.Contains(got.Body.String(), sentinel) {
		t.Fatal("upstream text reached logs or body")
	}
	for name, values := range got.Header() {
		if strings.Contains(name, sentinel) || strings.Contains(strings.Join(values, "\n"), sentinel) {
			t.Fatal("upstream text reached headers")
		}
	}
	got = configRequest(sh, configTestHost, "/assets/site.css", "")
	if got.Code != 200 || got.Body.String() != "body{}" || configCalls.Load() != 2 {
		t.Fatalf("recovered response = %d %q after %d config fetches", got.Code, got.Body, configCalls.Load())
	}
	requireConfigHeaders(t, got.Result().Header, true, true)
}

func TestGatewaySiteConfigCORS(t *testing.T) {
	for _, tc := range []struct {
		path   string
		status int
		fail   bool
	}{
		{"/assets/site.css", 200, false},
		{"/assets/miss.css", 404, false},
		{"/assets/site.css", 502, true},
		{"/about?", 301, false},
	} {
		f := newConfigSiteFixture()
		if tc.fail {
			delete(f.g.nodes, f.config)
		}
		active := f.handler(t, "domain "+configTestHost, nil)
		legacy := f.siteMapFixture.handler(t, "domain "+configTestHost)
		got := configRequest(active, configTestHost, tc.path, "")
		want := configRequest(legacy, configTestHost, tc.path, "")
		if got.Code != tc.status {
			t.Errorf("%s = %d, want %d", tc.path, got.Code, tc.status)
		}
		for _, header := range []string{"Access-Control-Allow-Origin", "Access-Control-Expose-Headers"} {
			if got.Header().Get(header) != want.Header().Get(header) || want.Header().Get(header) == "" {
				t.Errorf("%s: %s = %q, want %q", tc.path, header, got.Header().Get(header), want.Header().Get(header))
			}
		}
		if tc.status >= 400 {
			requireNoMapIDs(t, got)
		} else {
			requireMapHeaders(t, got, f.siteMapFixture)
		}
	}
}

func TestGatewaySiteConfigMapFailuresUnchanged(t *testing.T) {
	for _, invalid := range []bool{false, true} {
		f := newConfigSiteFixture()
		body := "fetch failed\n"
		if invalid {
			f.g.set(f.mapOut, "{")
			body = "invalid site map\n"
		} else {
			delete(f.g.nodes, f.mapOut)
		}
		active := f.handler(t, "domain "+configTestHost, nil)
		legacy := f.siteMapFixture.handler(t, "domain "+configTestHost)
		got := configRequest(active, configTestHost, "/", "")
		requireSameSiteResponse(t, got, configRequest(legacy, configTestHost, "/", ""))
		if got.Code != 502 || got.Body.String() != body || f.g.calls[f.config] != 0 {
			t.Fatalf("map failure = %d %q, fetches %v", got.Code, got.Body, f.g.calls)
		}
	}
}

func TestGatewaySiteConfigConcurrentRequests(t *testing.T) {
	f := newConfigSiteFixture()
	started, release := make(chan struct{}), make(chan struct{})
	configTxID, _, _ := splitOutpoint(f.config)
	sh := f.handler(t, "domain "+configTestHost, func(cfg *SiteHandlerConfig) {
		cfg.Content = configTestFetcher(func(ctx context.Context, txid string, vout int) ([]byte, string, error) {
			if txid == configTxID {
				select {
				case started <- struct{}{}:
				case <-release:
				}
				<-release
			}
			return f.g.Inscription(ctx, txid, vout)
		})
	})
	const requests = 50
	var wg sync.WaitGroup
	ready := make(chan struct{}, requests)
	allReady := make(chan struct{})
	for range requests {
		wg.Go(func() {
			ready <- struct{}{}
			<-allReady
			got := configRequest(sh, configTestHost, "/claim/miss", "")
			if got.Code != 200 {
				t.Errorf("concurrent response = %d", got.Code)
			}
		})
	}
	for range requests {
		<-ready
	}
	close(allReady)
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Error("config fetch never started")
	}
	close(release)
	wg.Wait()
	if f.g.calls[f.config] != 1 {
		t.Fatalf("config fetches = %d, want one", f.g.calls[f.config])
	}
}

func TestGatewaySiteConfigCacheLRU(t *testing.T) {
	f := newConfigSiteFixture()
	sh := f.handler(t, "domain "+configTestHost, nil)
	entry := sitesfile.Entry{Kind: "domain", Value: configTestHost}
	byPath := map[string]string{siteConfigMapKey: f.config, "index.html": f.index}
	check := func(index int, paths map[string]string, fetches int, wantFallback bool) {
		t.Helper()
		cfg, err := sh.loadSiteConfig(context.Background(), testOutpoint(1300+index, 0), paths, entry)
		_, matched := cfg.MatchFallback("/claim/miss")
		if err != nil || !cfg.Applied || matched != wantFallback || f.g.calls[f.config] != fetches {
			t.Fatalf("load %d = %+v (%v), fallback %v, fetches %d, want %d", index, cfg, err, matched, f.g.calls[f.config], fetches)
		}
	}
	for i := range 64 {
		check(i, byPath, i+1, true)
	}
	check(0, byPath, 64, true)
	check(64, map[string]string{siteConfigMapKey: f.config}, 65, false)
	check(0, byPath, 65, true)
	check(1, byPath, 66, true)
}

func TestGatewaySiteConfigDetachedFetch(t *testing.T) {
	f := newConfigSiteFixture()
	started := make(chan context.Context, 1)
	release := make(chan struct{})
	defer close(release)
	configTxID, _, _ := splitOutpoint(f.config)
	sh := f.handler(t, "domain "+configTestHost, func(cfg *SiteHandlerConfig) {
		cfg.Content = configTestFetcher(func(ctx context.Context, txid string, vout int) ([]byte, string, error) {
			if txid == configTxID {
				started <- ctx
				<-release
			}
			return f.g.Inscription(ctx, txid, vout)
		})
	})
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	result := make(chan error, 1)
	go func() {
		_, err := sh.loadSiteConfig(ctx, f.mapOut, map[string]string{siteConfigMapKey: f.config}, sitesfile.Entry{})
		result <- err
	}()
	select {
	case fetchCtx := <-started:
		cancel()
		if fetchCtx.Err() != nil {
			t.Fatalf("fetch canceled with requester: %v", fetchCtx.Err())
		}
		deadline, ok := fetchCtx.Deadline()
		if remaining := time.Until(deadline); !ok || remaining <= scopeScanTimeout-10*time.Second || remaining > scopeScanTimeout {
			t.Fatalf("fetch deadline = %v, remaining %s", deadline, remaining)
		}
	case <-ctx.Done():
		t.Fatal("config fetch never started")
	}
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("caller error = %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("canceled caller still waiting on config")
	}
}

func TestGatewaySiteConfigGateBeforePrepare(t *testing.T) {
	f := newConfigSiteFixture()
	sh := f.handler(t, "domain "+configTestHost, nil)
	got := configRequest(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		sh.serveMapEntry(w, req, f.index, 200, siteMapRoute{
			gate: func(w http.ResponseWriter, _ string) (string, bool) {
				http.Error(w, "gate unavailable", 502)
				return "", false
			},
			prepare: func(h http.Header, _ bool) { h.Set("Content-Security-Policy", "default-src 'none'") },
		})
	}), configTestHost, "/", "")
	if got.Code != 502 || got.Body.String() != "gate unavailable\n" || f.g.calls[f.index] != 0 {
		t.Fatalf("gate refusal = %d %q", got.Code, got.Body)
	}
	requireConfigHeaders(t, got.Result().Header, false, true)
}
