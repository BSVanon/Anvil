package main

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/doctor"
)

// listingTestConfig is a public node's defaults: tm_uhrp hosted, no named
// peers, not unlisted, empty publish_topics.
func listingTestConfig(t *testing.T) *config.Config {
	t.Helper()
	cfg, err := config.Parse([]byte("[node]\npublic_url = 'https://node.example'\n"))
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestStorageListsFilesRule(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*config.Config)
		want   bool
	}{
		{"public node", func(*config.Config) {}, true},
		{"public node without GASP sync", func(c *config.Config) { c.Overlay.EnableGASPSync = false }, true},
		{"closed by named peers", func(c *config.Config) { c.Overlay.NamedPeers = []string{"https://peer.example"} }, false},
		{"unlisted", func(c *config.Config) { c.Mesh.Unlisted = true }, false},
		{"closed mesh, no named peers, listed (the mesh rule does not enter)", func(c *config.Config) {
			c.Mesh.Closed = true
			c.Mesh.AllowedPeers = []string{"02" + strings.Repeat("a", 64)}
		}, true},
		{"publish_topics names tm_uhrp on a closed node", func(c *config.Config) {
			c.Overlay.NamedPeers = []string{"https://peer.example"}
			c.Mesh.Unlisted = true
			c.Overlay.PublishTopics = []string{"tm_uhrp", "ls_uhrp"}
		}, true},
		{"publish_topics without tm_uhrp on a public node", func(c *config.Config) { c.Overlay.PublishTopics = []string{"tm_users"} }, false},
		{"publish_topics with only ls_uhrp", func(c *config.Config) { c.Overlay.PublishTopics = []string{"ls_uhrp"} }, false},
		{"tm_uhrp not hosted", func(c *config.Config) { c.Overlay.BuiltinTopics = []string{"tm_users"} }, false},
		{"tm_uhrp not hosted though published", func(c *config.Config) {
			c.Overlay.BuiltinTopics = []string{"tm_users"}
			c.Overlay.PublishTopics = []string{"tm_uhrp"}
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := listingTestConfig(t)
			tc.mutate(cfg)
			if got := storageListsFiles(cfg); got != tc.want {
				t.Fatalf("storageListsFiles = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestWalletSpendersNameStorageAdvertsOnlyWhenListing(t *testing.T) {
	cfg := listingTestConfig(t)
	cfg.Storage.Enabled = true
	cfg.Overlay.EnableGASPSync = false // no SHIP/SLAP spender either way
	if got := strings.Join(walletSpenders(cfg, false), ","); got != "storage adverts" {
		t.Fatalf("listing node spenders = %q", got)
	}
	cfg.Mesh.Unlisted = true
	if got := walletSpenders(cfg, false); len(got) != 0 {
		t.Fatalf("unlisted node spenders = %q, want none", got)
	}
}

func TestDoctorStoragePriceRowFollowsListing(t *testing.T) {
	for _, tc := range []struct {
		name     string
		price    float64
		unlisted bool
		want     string
	}{
		{"subsidy, listing", 0, false, "this node pays each advertisement (the operator's subsidy)"},
		{"subsidy, not listing", 0, true, "this node does not list its files, so it pays no advertisement"},
		{"priced, listing", 500, false, "storage price is 500 sats per GB-month, never under the advertisement fee\n"},
		{"priced, not listing", 500, true, "never under the advertisement fee floor; this node does not list its files"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := listingTestConfig(t)
			cfg.Storage.Enabled = true
			cfg.API.AuthToken = "token"
			cfg.Mesh.Unlisted = tc.unlisted
			original := doctorReportAdminGet
			doctorReportAdminGet = func(string, string) map[string]interface{} {
				return map[string]interface{}{"results": []interface{}{map[string]interface{}{
					"section": "storage", "id": "storage.price_zero", "status": "ok",
					"fields": map[string]interface{}{"price_per_gb_month_sats": tc.price},
				}}}
			}
			t.Cleanup(func() { doctorReportAdminGet = original })
			out := captureStdout(t, func() { doctorStorageChecks(cfg, true) })
			if !strings.Contains(out, tc.want) {
				t.Fatalf("price row = %q, want %q", out, tc.want)
			}
			if tc.unlisted && strings.Contains(out, "pays each advertisement") {
				t.Fatalf("an unlisted node claims to pay adverts: %q", out)
			}
		})
	}
}

func TestDoctorGatewayPublicURLRowNamesWhatPublishesIt(t *testing.T) {
	closed := func() *config.Config {
		cfg := listingTestConfig(t)
		cfg.Gateway.Enabled = true
		cfg.Gateway.AcceptTOS = true
		cfg.Gateway.SitesFile = t.TempDir() + "/gateway-sites.conf"
		cfg.Overlay.NamedPeers = []string{"https://peer.example"}
		cfg.Mesh.AllowedPeers = []string{"02" + strings.Repeat("a", 64)}
		cfg.Mesh.Unlisted = true
		cfg.Storage.Enabled = true
		cfg.Node.Contact = "ops@example.org" // the web push subject names the contact, not the URL
		return cfg
	}
	t.Run("closed gateway with storage: nothing publishes the URL", func(t *testing.T) {
		out := captureStdout(t, func() { doctorGatewayChecks(closed(), noAPIURL, noTXTStatus, noPortBound) })
		if !strings.Contains(out, "✓ [node] public_url is set and nothing publishes it") || strings.Contains(out, "public_url is set on a gateway") {
			t.Fatalf("closed gateway public_url row:\n%s", out)
		}
	})
	t.Run("listing files publishes it in UHRP adverts", func(t *testing.T) {
		cfg := closed()
		cfg.Overlay.EnableGASPSync = false
		cfg.Overlay.PublishTopics = []string{"tm_uhrp", "ls_uhrp"}
		out := captureStdout(t, func() { doctorGatewayChecks(cfg, noAPIURL, noTXTStatus, noPortBound) })
		if !strings.Contains(out, "⚠ [node] public_url is set on a gateway node and published by UHRP file adverts —") {
			t.Fatalf("listing gateway public_url row:\n%s", out)
		}
	})
	t.Run("with no contact the web push subject carries it", func(t *testing.T) {
		cfg := closed()
		cfg.Node.Contact = ""
		out := captureStdout(t, func() { doctorGatewayChecks(cfg, noAPIURL, noTXTStatus, noPortBound) })
		if !cfg.Push.Enabled || !strings.Contains(out, "published by the web push subject —") {
			t.Fatalf("push=%v public_url row:\n%s", cfg.Push.Enabled, out)
		}
	})
	t.Run("a public gateway names every path that is on", func(t *testing.T) {
		cfg := listingTestConfig(t)
		cfg.Gateway.Enabled = true
		cfg.Gateway.SitesFile = t.TempDir() + "/gateway-sites.conf"
		cfg.Storage.Enabled = true
		out := captureStdout(t, func() { doctorGatewayChecks(cfg, noAPIURL, noTXTStatus, noPortBound) })
		if !strings.Contains(out, "published by SHIP/SLAP adverts, UHRP file adverts, the public /mesh/nodes view and heartbeats") {
			t.Fatalf("public gateway public_url row:\n%s", out)
		}
	})
}

func TestStorageStatusTextShowsListing(t *testing.T) {
	for _, tc := range []struct {
		listing any
		want    string
	}{
		{true, "listing:   on (each file gets a UHRP advert)"},
		{false, "listing:   off (files are stored and served with no UHRP advert)"},
	} {
		var out bytes.Buffer
		printStorageResult(&out, map[string]any{"enabled": true, "listing": tc.listing})
		if !strings.Contains(out.String(), tc.want) {
			t.Fatalf("status text = %q, want %q", out.String(), tc.want)
		}
	}
}

// The CLI gateway row and the structured gateway.public_url row read the same
// publishers list and agree on the same configuration.
func TestGatewayPublicURLRowsAgree(t *testing.T) {
	deuLike := func() *config.Config {
		cfg := listingTestConfig(t)
		cfg.Gateway.Enabled = true
		cfg.Gateway.SitesFile = t.TempDir() + "/gateway-sites.conf"
		cfg.Overlay.NamedPeers = []string{"https://peer.example"}
		cfg.Mesh.Unlisted = true
		cfg.Storage.Enabled = true
		cfg.Node.Contact = "ops@example.org"
		return cfg
	}
	for _, tc := range []struct {
		name   string
		mutate func(*config.Config)
		want   []string
	}{
		{"closed, unlisted, no publish_topics, contact set", func(*config.Config) {}, nil},
		{"closed, unlisted, push off", func(c *config.Config) { c.Node.Contact, c.Push.Enabled = "", false }, nil},
		{"push on with no contact", func(c *config.Config) { c.Node.Contact = "" }, []string{"push_subject"}},
		{"publish_topics with tm_uhrp", func(c *config.Config) { c.Overlay.PublishTopics = []string{"tm_uhrp", "ls_uhrp"} },
			[]string{"ship_slap_adverts", "uhrp_file_adverts"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := deuLike()
			tc.mutate(cfg)
			in := baseDoctorInputs(cfg)
			report := doctor.Collect(context.Background(), doctor.Inputs{
				Configured: true, GatewayEnabled: true, NamedPeerCount: in.NamedPeerCount,
				PublicURLPresent: in.PublicURLPresent, PublicURLPublishers: in.PublicURLPublishers,
			})
			var row doctor.Result
			for _, r := range report.Results {
				if r.ID == "gateway.public_url" {
					row = r
				}
			}
			named, _ := row.Fields["published_by"].([]string)
			out := captureStdout(t, func() { doctorGatewayChecks(cfg, noAPIURL, noTXTStatus, noPortBound) })
			if len(tc.want) == 0 {
				if row.Status != doctor.StatusOK || !strings.Contains(out, "✓ [node] public_url is set and nothing publishes it") {
					t.Fatalf("structured %#v, CLI:\n%s", row, out)
				}
				return
			}
			if row.Status != doctor.StatusWarn || strings.Join(named, ",") != strings.Join(tc.want, ",") ||
				!strings.Contains(out, "published by "+publicURLPublisherText(tc.want)+" —") {
				t.Fatalf("structured %#v, want warn naming %v; CLI:\n%s", row, tc.want, out)
			}
		})
	}
}
