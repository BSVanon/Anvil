package gateway

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"reflect"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/sitesfile"
)

func TestGatewaySiteConfigScopeAndDiagnostics(t *testing.T) {
	f := newConfigSiteFixture()
	f.g.set(f.config, `{"v":1,"fallback":[{"prefix":"claim/","file":"index.html"}],"headers":{"Referrer-Policy":"no-referrer"}}`)
	entry := sitesfile.Entry{Kind: "domain", Value: configTestHost}
	inventory := &Inventory{existing: []string{entry.Value}}
	for _, tc := range []struct {
		reason            string
		on, enable, apply bool
		issue             string
	}{
		{reason: "off"},
		{reason: "existing_not_enabled", on: true, issue: "existing_not_enabled"},
		{reason: "enabled", on: true, enable: true, apply: true},
		{reason: "new_site", on: true, apply: true},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			sh := f.handler(t, "domain "+entry.Value, func(cfg *SiteHandlerConfig) {
				cfg.SiteConfig = tc.on
				cfg.SiteConfigInventory = inventory
				if tc.enable {
					cfg.SiteConfigEnabled = []string{entry.Value}
				}
				if tc.reason == "new_site" {
					cfg.SiteConfigInventory = &Inventory{}
				}
			})
			response := configRequest(sh, entry.Value, "/claim/missing", "")
			if (response.Code == http.StatusOK) != tc.apply {
				t.Fatalf("unexpected fallback status %d", response.Code)
			}
			report, err := sh.ScopeReport(t.Context(), entry, time.Second)
			if err != nil {
				t.Fatal(err)
			}
			data, err := json.Marshal(report)
			if err != nil {
				t.Fatal(err)
			}
			var wire struct {
				SiteConfig struct {
					Present, Applied bool
					Reason           string
					Fallbacks        int
					Headers, Issues  []string
				} `json:"site_config"`
			}
			if err := json.Unmarshal(data, &wire); err != nil {
				t.Fatal(err)
			}
			block := wire.SiteConfig
			if !block.Present || block.Applied != tc.apply || block.Reason != tc.reason ||
				(len(block.Headers) > 0) != tc.apply || (block.Fallbacks > 0) != tc.apply {
				t.Fatalf("unexpected site_config %+v", block)
			}
			var diagnostics []SiteConfigDiagnostic
			issues := []string{}
			if tc.issue != "" {
				issues = append(issues, tc.issue)
				diagnostics = append(diagnostics, SiteConfigDiagnostic{Host: entry.Value, SiteConfigIssue: SiteConfigIssue{Code: tc.issue, Count: 1}})
			}
			if !reflect.DeepEqual(block.Issues, issues) || !reflect.DeepEqual(sh.SiteConfigDiagnostics(), diagnostics) {
				t.Fatalf("issues %+v, diagnostics %+v", block.Issues, sh.SiteConfigDiagnostics())
			}
		})
	}
}

func TestGatewaySiteConfigReloadReplacesAdmissionWarning(t *testing.T) {
	f := newConfigSiteFixture()
	f.g.set(f.config, `{"v":1,"fallback":[{"prefix":"claim/","file":"index.html"}]}`)
	domain := sitesfile.Entry{Kind: "domain", Value: configTestHost}
	origin := sitesfile.Entry{Kind: "origin", Value: f.origin}
	originLine := "origin " + origin.Value + "\n"
	sh := f.handler(t, "domain "+domain.Value+"\n"+originLine, func(cfg *SiteHandlerConfig) {
		cfg.SiteConfigInventory = &Inventory{existing: []string{origin.Value, domain.Value}}
		cfg.SiteConfigEnabled = []string{origin.Value}
	})
	first := configRequest(sh, domain.Value, "/claim/missing", "")
	want := []SiteConfigDiagnostic{{Host: domain.Value, SiteConfigIssue: SiteConfigIssue{Code: "existing_not_enabled", Count: 1}}}
	if got := sh.SiteConfigDiagnostics(); first.Code != http.StatusNotFound || !reflect.DeepEqual(got, want) {
		t.Fatalf("domain admission: status %d, diagnostics %+v", first.Code, got)
	}
	requireNoMapIDs(t, first)
	if err := os.WriteFile(sh.policy.sites.path, []byte(originLine), 0600); err != nil {
		t.Fatal(err)
	}
	sh.policy.sites.Reload()
	after := configRequest(sh, domain.Value, "/claim/missing", "")
	if after.Code != http.StatusOK || after.Header().Get(siteMapHeader) != f.mapOut {
		t.Fatalf("origin admission: status %d, map %q", after.Code, after.Header().Get(siteMapHeader))
	}
	if got := sh.SiteConfigDiagnostics(); len(got) != 0 {
		t.Fatalf("origin admission retained stale diagnostics: %+v", got)
	}
}

func TestGatewaySiteConfigIssueRecord(t *testing.T) {
	sh := &SiteHandler{siteConfigs: &siteConfigCache{}}
	issue := []SiteConfigIssue{{Code: "header_invalid", Count: 2}}
	first := sh.observeSiteConfig("first.example", "a", sitesfile.Entry{})
	sh.siteConfigIssues.finish(first, issue)
	sh.siteConfigIssues.finish(sh.observeSiteConfig("first.example", "a", sitesfile.Entry{}), nil)
	if got := sh.SiteConfigDiagnostics(); len(got) != 1 || got[0].Count != 2 {
		t.Fatalf("same map observation overwrote issue: %+v", got)
	}
	sh.siteConfigIssues.finish(sh.observeSiteConfig("first.example", "b", sitesfile.Entry{}), nil)
	sh.siteConfigIssues.finish(first, issue)
	if got := sh.SiteConfigDiagnostics(); len(got) != 0 {
		t.Fatalf("stale observation replaced new map: %+v", got)
	}
	for i := range 257 {
		sh.siteConfigIssues.finish(sh.observeSiteConfig(fmt.Sprintf("site-%03d.example", i), "a", sitesfile.Entry{}), issue)
	}
	if got := sh.SiteConfigDiagnostics(); len(got) != 256 || got[0].Host != "site-001.example" {
		t.Fatalf("bounded diagnostics: %d entries", len(got))
	}
}
