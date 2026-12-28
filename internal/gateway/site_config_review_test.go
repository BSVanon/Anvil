package gateway

import (
	"context"
	"errors"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/sitesfile"
)

func TestGatewaySiteConfigUnavailableLegacyParity(t *testing.T) {
	for _, tc := range []struct {
		name, path string
		status     int
	}{
		{"index", "/", 200},
		{"asset", "/assets/site.css", 200},
		{"folder", "/about?x=%2F", 301},
		{"missing", "/claim/missing", 404},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newConfigSiteFixture()
			entry := sitesfile.Entry{Kind: "domain", Value: configTestHost}
			lines := "domain " + configTestHost
			legacy := f.siteMapFixture.handler(t, lines)
			want := configRequest(legacy, configTestHost, tc.path, "")
			if want.Code != tc.status {
				t.Fatalf("legacy status = %d, want %d", want.Code, tc.status)
			}
			var calls atomic.Int32
			configTxID, _, _ := splitOutpoint(f.config)
			active := f.handler(t, lines, func(cfg *SiteHandlerConfig) {
				cfg.SiteConfigInventory = &Inventory{existing: []string{entry.Value}}
				cfg.Content = configTestFetcher(func(ctx context.Context, txid string, vout int) ([]byte, string, error) {
					if txid == configTxID {
						calls.Add(1)
						return nil, "", errors.New("config unavailable")
					}
					return f.g.Inscription(ctx, txid, vout)
				})
			})
			requireSameSiteResponse(t, configRequest(active, configTestHost, tc.path, ""), want)
			result := active.siteMaps.load(t.Context(), f.mapOut)
			config, err := active.loadSiteConfig(t.Context(), f.mapOut, result.byPath, entry)
			if err != nil || !config.Listed || config.Applied {
				t.Fatalf("legacy diagnostic = %+v, %v", config, err)
			}
			requireSiteIssue(t, config.Issues, "existing_not_enabled")
			requireSameSiteResponse(t, configRequest(active, configTestHost, tc.path, ""), want)
			if got := calls.Load(); got != 0 {
				t.Fatalf("config fetches after routing and diagnostics = %d, want 0", got)
			}
		})
	}
}

func TestGatewaySiteConfigUncooperativeFetchDeadline(t *testing.T) {
	f := newConfigSiteFixture()
	started := make(chan struct{})
	release := make(chan struct{})
	defer close(release)
	var calls atomic.Int32
	configTxID, _, _ := splitOutpoint(f.config)
	sh := f.handler(t, "domain "+configTestHost, func(cfg *SiteHandlerConfig) {
		cfg.Content = configTestFetcher(func(ctx context.Context, txid string, vout int) ([]byte, string, error) {
			if txid == configTxID {
				if calls.Add(1) == 1 {
					close(started)
				}
				<-release
			}
			return f.g.Inscription(ctx, txid, vout)
		})
	})
	sh.siteConfigs.timeout = 25 * time.Millisecond
	request := func() <-chan *httptest.ResponseRecorder {
		response := make(chan *httptest.ResponseRecorder, 1)
		go func() { response <- configRequest(sh, configTestHost, "/", "") }()
		return response
	}
	first := request()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("config fetch did not start")
	}
	checkDeadline := func(response <-chan *httptest.ResponseRecorder) {
		t.Helper()
		select {
		case got := <-response:
			if got.Code != 502 || got.Body.String() != "site config unavailable\n" || got.Header().Get("Cache-Control") != "no-store" {
				t.Fatalf("deadline response = %d %v %q", got.Code, got.Header(), got.Body)
			}
			requireConfigHeaders(t, got.Result().Header, false, true)
			requireMapHeaders(t, got, f.siteMapFixture)
		case <-time.After(time.Second):
			t.Fatal("eligible request waited past the detached deadline")
		}
	}
	checkDeadline(first)
	checkDeadline(request())
	if got := calls.Load(); got != 1 {
		t.Fatalf("config fetches before blocked worker returned = %d, want 1", got)
	}
}
