package gateway

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/fsutil"
	"github.com/BSVanon/Anvil/internal/sitesfile"
)

func requireSameSiteResponse(t *testing.T, got, want *httptest.ResponseRecorder) {
	t.Helper()
	if got.Code != want.Code || got.Body.String() != want.Body.String() ||
		!reflect.DeepEqual(got.Result().Header, want.Result().Header) {
		t.Fatalf("response = %d %v %q, want %d %v %q", got.Code, got.Result().Header, got.Body,
			want.Code, want.Result().Header, want.Body)
	}
}

func requireSiteIssue(t *testing.T, issues []SiteConfigIssue, code string) {
	t.Helper()
	want := []SiteConfigIssue{{Code: code, Count: 1}}
	if !reflect.DeepEqual(issues, want) {
		t.Fatalf("issues = %+v, want %+v", issues, want)
	}
}

func TestGatewaySiteConfigWholeDrop(t *testing.T) {
	for name, raw := range map[string]string{
		"too_large":       strings.Repeat(" ", siteConfigMaxBytes+1),
		"invalid_json":    "<p>ordinary file</p>",
		"duplicate_key":   `{"v":1,"v":1,"headers":{"Referrer-Policy":"no-referrer"}}`,
		"unknown_version": `{"v":2,"headers":{"Referrer-Policy":"no-referrer"}}`,
	} {
		t.Run(name, func(t *testing.T) {
			f := newConfigSiteFixture()
			f.g.set(f.config, raw)
			active := f.handler(t, "domain "+configTestHost, nil)
			legacy := f.handler(t, "domain "+configTestHost, func(cfg *SiteHandlerConfig) { cfg.SiteConfig = false })
			for _, path := range []string{"/", "/exact", "/claim/miss", "/about?", "/_anvil/site.json"} {
				requireSameSiteResponse(t, configRequest(active, configTestHost, path, ""), configRequest(legacy, configTestHost, path, ""))
			}
			entry := sitesfile.Entry{Kind: "domain", Value: configTestHost}
			byPath := map[string]string{siteConfigMapKey: f.config}
			got, err := active.loadSiteConfig(context.Background(), f.mapOut, byPath, entry)
			if err != nil || !got.Listed || got.Applied {
				t.Fatalf("config = %+v, %v", got, err)
			}
			requireSiteIssue(t, got.Issues, name)
		})
	}
}

func TestGatewaySiteConfigPreactivation(t *testing.T) {
	f := newConfigSiteFixture()
	legacy := f.siteMapFixture.handler(t, "domain "+configTestHost)
	off := f.handler(t, "domain "+configTestHost, func(cfg *SiteHandlerConfig) { cfg.SiteConfig = false })
	for _, path := range []string{"/", "/claim/miss", "/about?", "/_anvil/site.json"} {
		requireSameSiteResponse(t, configRequest(off, configTestHost, path, ""), configRequest(legacy, configTestHost, path, ""))
	}
	if f.g.calls[f.config] != 2 {
		t.Fatalf("off handlers' config-file fetches = %d, want only the two exact file requests", f.g.calls[f.config])
	}
	on := f.handler(t, "domain "+configTestHost, nil)
	got := configRequest(on, configTestHost, "/claim/miss", "")
	if got.Code != 200 {
		t.Fatalf("new site fallback = %d", got.Code)
	}
	requireConfigHeaders(t, got.Result().Header, true, true)
	file := configRequest(on, configTestHost, "/_anvil/site.json", "")
	if file.Code != 200 || file.Body.String() != configTestJSON || file.Header().Get(outpointHeader) != f.config {
		t.Fatalf("config file = %d %q", file.Code, file.Body)
	}
}

func TestGatewaySiteConfigLegacyCollision(t *testing.T) {
	for _, tc := range []struct {
		name, raw, referrer string
		fallback            bool
	}{
		{"version", `{"v":1}`, "", false},
		{"headers", `{"v":1,"headers":{"Referrer-Policy":"no-referrer"}}`, "no-referrer", false},
		{"fallback", `{"v":1,"fallback":[{"prefix":"a/","file":"index.html"}]}`, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newConfigSiteFixture()
			f.g.set(f.config, tc.raw)
			entry := sitesfile.Entry{Kind: "domain", Value: configTestHost}
			inv := LoadOrCreateInventory(filepath.Join(t.TempDir(), "inventory.json"), []sitesfile.Entry{entry}, nil)
			siteLines := "domain " + configTestHost + "\ndomain added.example.org"
			legacy := f.siteMapFixture.handler(t, siteLines)
			gated := f.handler(t, siteLines, func(cfg *SiteHandlerConfig) { cfg.SiteConfigInventory = inv })
			for _, path := range []string{"/", "/exact", "/a/miss", "/about?", "/about/", "/_anvil/site.json", "/?seq=1", "/content/" + f.index} {
				requireSameSiteResponse(t, configRequest(gated, configTestHost, path, ""), configRequest(legacy, configTestHost, path, ""))
			}
			result := gated.siteMaps.load(context.Background(), f.mapOut)
			check := func(sh *SiteHandler, entry sitesfile.Entry, applied bool) {
				t.Helper()
				cfg, err := sh.loadSiteConfig(context.Background(), f.mapOut, result.byPath, entry)
				if err != nil || !cfg.Listed || cfg.Applied != applied {
					t.Fatalf("config = %+v, %v, applied want %v", cfg, err, applied)
				}
				if !applied {
					requireSiteIssue(t, cfg.Issues, "existing_not_enabled")
				}
			}
			check(gated, entry, false)
			enabled := f.handler(t, siteLines, func(cfg *SiteHandlerConfig) {
				cfg.SiteConfigInventory = inv
				cfg.SiteConfigEnabled = []string{entry.Value}
			})
			check(enabled, entry, true)
			check(gated, sitesfile.Entry{Kind: "domain", Value: "added.example.org"}, true)
			wantStatus := 404
			if tc.fallback {
				wantStatus = 200
			}
			for _, got := range []*httptest.ResponseRecorder{
				configRequest(enabled, configTestHost, "/a/miss", ""),
				configRequest(gated, "added.example.org", "/a/miss", ""),
			} {
				if got.Code != wantStatus || got.Header().Get("Referrer-Policy") != tc.referrer {
					t.Errorf("enabled response = %d %v", got.Code, got.Header())
				}
			}
			requireSameSiteResponse(t, configRequest(gated, configTestHost, "/a/miss", ""), configRequest(legacy, configTestHost, "/a/miss", ""))
		})
	}
}

func TestGatewaySiteConfigInventoryFaultDefersEnablement(t *testing.T) {
	for _, fault := range []string{"inventory_reset", "inventory_unwritten"} {
		t.Run(fault, func(t *testing.T) {
			f := newConfigSiteFixture()
			entry := sitesfile.Entry{Kind: "domain", Value: configTestHost}
			path := filepath.Join(t.TempDir(), "inventory.json")
			var writer func(string, []byte, fsutil.WriteOptions) error
			if fault == "inventory_reset" {
				if err := os.WriteFile(path, []byte("{broken"), 0600); err != nil {
					t.Fatal(err)
				}
			} else {
				writer = func(string, []byte, fsutil.WriteOptions) error { return errors.New("write failed") }
			}
			handler := func(writer func(string, []byte, fsutil.WriteOptions) error) *SiteHandler {
				inv := LoadOrCreateInventory(path, []sitesfile.Entry{entry}, writer)
				return f.handler(t, "domain "+entry.Value, func(cfg *SiteHandlerConfig) {
					cfg.SiteConfigInventory = inv
					cfg.SiteConfigEnabled = []string{entry.Value}
				})
			}
			faulted := handler(writer)
			requireSiteIssue(t, faulted.siteConfigInventory.Issues(), fault)
			got := configRequest(faulted, entry.Value, "/claim/missing", "")
			if got.Code != http.StatusNotFound || got.Header().Get("Referrer-Policy") != "" || f.g.calls[f.config] != 0 {
				t.Errorf("faulted start: status %d, header %q, config fetches %d",
					got.Code, got.Header().Get("Referrer-Policy"), f.g.calls[f.config])
			}
			clean := handler(nil)
			if issues := clean.siteConfigInventory.Issues(); len(issues) != 0 {
				t.Fatalf("clean start reported inventory issues: %+v", issues)
			}
			calls := f.g.calls[f.config]
			got = configRequest(clean, entry.Value, "/claim/missing", "")
			if got.Code != http.StatusOK || got.Header().Get("Referrer-Policy") != "no-referrer" || f.g.calls[f.config] != calls+1 {
				t.Fatalf("clean start: status %d, header %q, new config fetches %d",
					got.Code, got.Header().Get("Referrer-Policy"), f.g.calls[f.config]-calls)
			}
		})
	}
}

func TestGatewaySiteConfigEntrySelection(t *testing.T) {
	f := newConfigSiteFixture()
	domain := sitesfile.Entry{Kind: "domain", Value: configTestHost}
	origin := sitesfile.Entry{Kind: "origin", Value: f.origin}
	inv := LoadOrCreateInventory(filepath.Join(t.TempDir(), "inventory.json"), []sitesfile.Entry{domain, origin}, nil)
	for _, tc := range []struct {
		name, lines string
		enabled     []string
		entry       sitesfile.Entry
		status      int
	}{
		{"domain matches", "domain " + configTestHost, nil, domain, 404},
		{"origin matches", "origin " + f.origin, nil, origin, 404},
		{"enable origin", "origin " + f.origin, []string{f.origin}, origin, 200},
		{"domain owns", "domain " + configTestHost + "\norigin " + f.origin, []string{f.origin}, domain, 404},
		{"enable domain", "domain " + configTestHost + "\norigin " + f.origin, []string{configTestHost}, domain, 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sh := f.handler(t, tc.lines, func(cfg *SiteHandlerConfig) {
				cfg.SiteConfigInventory, cfg.SiteConfigEnabled = inv, tc.enabled
			})
			if got, ok := sh.policy.AllowedEntry(context.Background(), configTestHost); !ok || got != tc.entry {
				t.Fatalf("entry = %+v, %v, want %+v", got, ok, tc.entry)
			}
			got := configRequest(sh, configTestHost, "/claim/miss", "")
			if got.Code != tc.status {
				t.Fatalf("response = %d, want %d", got.Code, tc.status)
			}
			requireConfigHeaders(t, got.Result().Header, tc.status == 200, true)
		})
	}
}

func TestGatewaySiteConfigPinnedMap(t *testing.T) {
	f := newConfigSiteFixture()
	pinnedConfig := testOutpoint(1210, 0)
	f.g.set(f.origin, string(siteMapJSON(siteMapPair(siteConfigMapKey, pinnedConfig), siteMapPair("exact", f.exact))))
	f.g.setContentType(f.origin, siteMapContentType)
	f.g.set(pinnedConfig, `{"v":1,"headers":{"Referrer-Policy":"same-origin"},"fallback":[{"prefix":"claim/","file":"exact"}]}`)
	sh := f.handler(t, "domain "+configTestHost+" pin-seq 0", nil)
	got := configRequest(sh, configTestHost, "/claim/miss", "")
	if got.Code != 200 || got.Header().Get(siteMapHeader) != f.origin ||
		got.Header().Get("Referrer-Policy") != "same-origin" || got.Body.String() != "exact wins" ||
		f.g.calls[pinnedConfig] != 1 || f.g.calls[f.mapOut] != 0 || f.g.calls[f.config] != 0 {
		t.Fatalf("pinned response = %d %v %q, fetches %v", got.Code, got.Header(), got.Body, f.g.calls)
	}
}

func TestGatewaySiteConfigOutsideSiteRouter(t *testing.T) {
	f := newConfigSiteFixture()
	directory := &directoryGraph{graphContent: f.g}
	mux := http.NewServeMux()
	mux.Handle("GET /content/{origin}/{path...}", newContentDirectory(directory))
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) })
	sh := f.handler(t, "origin "+f.origin, nil)
	router := &Router{API: mux, Sites: sh, APIHost: "api.example.org", APIIPs: NewAPIIPSet([]string{"192.0.2.1"}), IsolatedHost: "isolated.example.org"}
	for _, host := range []string{"api.example.org", "192.0.2.1", "localhost", "127.0.0.1", "[::1]", "key.isolated.example.org"} {
		got := configRequest(router, host, "/", "")
		if got.Code != 204 {
			t.Errorf("%s response = %d, want API 204", host, got.Code)
		}
		requireConfigHeaders(t, got.Result().Header, false, true)
	}
	path := "/content/" + f.mapOut + "/"
	for _, tc := range []struct {
		suffix, body string
		status       int
	}{
		{"exact", "exact wins", 200},
		{"claim/miss", "custom missing", 404},
	} {
		got := configRequest(router, router.APIHost, path+tc.suffix, "")
		if got.Code != tc.status || got.Body.String() != tc.body {
			t.Errorf("directory response = %d %q", got.Code, got.Body)
		}
		requireConfigHeaders(t, got.Result().Header, false, true)
	}
	directory.refused = map[string]string{f.exact: "content refused"}
	got := configRequest(router, router.APIHost, path+"exact", "")
	if got.Code != 404 || got.Body.String() != "content refused\n" || got.Header().Get(siteMapHeader) != "" {
		t.Fatalf("directory refusal = %d %v %q", got.Code, got.Header(), got.Body)
	}
	requireConfigHeaders(t, got.Result().Header, false, true)
	if f.g.calls[f.config] != 0 {
		t.Fatalf("non-site config fetches = %d", f.g.calls[f.config])
	}
	got = configRequest(router, configTestHost, "/exact", "")
	requireConfigHeaders(t, got.Result().Header, true, true)
}
