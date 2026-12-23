package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/api"
	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/overlay/federation"
	"github.com/BSVanon/Anvil/internal/wallet"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
)

func adminDoctorAdvertFor(t *testing.T, source func() api.AdvertDoctorState) {
	t.Helper()
	server := api.NewServer(api.ServerConfig{AuthToken: "token", Admin: api.AdminConfig{
		FederationAdvert: source,
	}})
	original := doctorReportAdminGet
	doctorReportAdminGet = func(_ string, token string) map[string]interface{} {
		req := httptest.NewRequest(http.MethodGet, "/admin/doctor", nil)
		req.Header.Set("X-Anvil-Auth", token)
		recorder := httptest.NewRecorder()
		server.Handler().ServeHTTP(recorder, req)
		var response map[string]interface{}
		if recorder.Code != http.StatusOK || json.Unmarshal(recorder.Body.Bytes(), &response) != nil {
			return nil
		}
		return response
	}
	t.Cleanup(func() { doctorReportAdminGet = original })
}

func TestCLIDoctorAdvertURLAndGateState(t *testing.T) {
	cfg := &config.Config{}
	cfg.API.AuthToken = "token"
	state := api.AdvertDoctorState{Advertising: true, PublicURL: "http://1.2.3.4:9333"}
	adminDoctorAdvertFor(t, func() api.AdvertDoctorState { return state })
	assertAdvertDoctorCLI(t, cfg, "  ⚠ "+federation.HostingURLNotAdvertisableMessage+" (paused <nil>, failure streak 0, next allowed <nil>)\n")

	next := time.Date(2026, 12, 12, 18, 0, 0, 0, time.UTC)
	state = api.AdvertDoctorState{
		Advertising: true, PublicURL: "https://h.example", PausedReason: "backing off", FailureStreak: 3, NextAllowed: next,
	}
	assertAdvertDoctorCLI(t, cfg, "  ⚠ SHIP/SLAP advertisement mint failures are backing off (paused backing off, failure streak 3, next allowed 2026-12-12T18:00:00Z)\n")

	state = api.AdvertDoctorState{Advertising: true, PublicURL: "https://h.example"}
	assertAdvertDoctorCLI(t, cfg, "  ✓ SHIP/SLAP advertisement URL and mint gate are healthy\n")
}

func assertAdvertDoctorCLI(t *testing.T, cfg *config.Config, want string) {
	t.Helper()
	var code int
	out := captureStdout(t, func() { code = doctorAdvertChecks(cfg, true) })
	if out != want || code != 0 {
		t.Errorf("advert doctor CLI = %q (exit %d), want %q (exit 0)", out, code, want)
	}
}

func assertAdvertDoctorRow(t *testing.T, want string) {
	t.Helper()
	report := doctorReportAdminGet("/admin/doctor", "token")
	results, _ := report["results"].([]any)
	for _, value := range results {
		row, _ := value.(map[string]any)
		if row["id"] != "federation.advert_url" {
			continue
		}
		got, err := json.Marshal(row)
		if err != nil || string(got) != want {
			t.Fatalf("advert doctor row = %s (%v)\nwant %s", got, err, want)
		}
		return
	}
	t.Fatal("operator doctor report has no advertisement row")
}

func TestCLIDoctorAdvertFunding(t *testing.T) {
	f := newMintFixture(t, t.TempDir())
	cfg := &config.Config{}
	cfg.API.AuthToken = "token"
	cfg.Node.PublicURL = "https://h.example"
	cfg.Overlay.EnableGASPSync = true
	rt := &nodeRuntime{cfg: cfg, v3Eng: &engine.Engine{}, advertMintGate: f.gate}
	adminDoctorAdvertFor(t, rt.adminConfig().FederationAdvert)
	f.gate.noteFunding(true)
	assertAdvertDoctorRow(t, `{"fields":{"advertisable":true,"failure_streak":0,"paused_reason":"advert_no_verified_funding","public_url":"h.example"},"id":"federation.advert_url","section":"federation","status":"warn","summary":"SHIP/SLAP advertisement mints need verified funding. Fund the node with a mined coin."}`)
	out := captureStdout(t, func() { doctorAdvertChecks(rt.cfg, true) })
	if !strings.Contains(out, "Fund the node with a mined coin.") {
		t.Fatalf("doctor CLI funding remedy: %s", out)
	}
	f.gate.noteFunding(true, true)
	assertAdvertDoctorRow(t, `{"fields":{"advertisable":true,"failure_streak":0,"paused_reason":"advert_funding_unconfirmed","public_url":"h.example"},"id":"federation.advert_url","section":"federation","status":"warn","summary":"A wallet coin that can fund SHIP/SLAP advertisements is waiting for confirmation. Wait for the next block."}`)
	f.gate.noteFunding(false)
	assertAdvertDoctorRow(t, `{"fields":{"advertisable":true,"failure_streak":0,"public_url":"h.example"},"id":"federation.advert_url","section":"federation","status":"ok","summary":"check passed"}`)
}

func TestCLIDoctorAdvertBackoffAndURLPriority(t *testing.T) {
	f := newMintFixture(t, t.TempDir())
	cfg := &config.Config{}
	cfg.API.AuthToken = "token"
	cfg.Node.PublicURL = "https://h.example"
	cfg.Overlay.EnableGASPSync = true
	rt := &nodeRuntime{cfg: cfg, v3Eng: &engine.Engine{}, advertMintGate: f.gate}
	adminDoctorAdvertFor(t, rt.adminConfig().FederationAdvert)
	for range 3 {
		f.gate.RecordCreateFailure()
	}
	const backoff = `{"fields":{"advertisable":true,"failure_streak":3,"next_allowed":"2027-01-15T10:00:00Z","paused_reason":"backing off after failed advertisement mints","public_url":"h.example"},"id":"federation.advert_url","section":"federation","status":"warn","summary":"check needs attention"}`
	assertAdvertDoctorRow(t, backoff)
	assertAdvertDoctorCLI(t, cfg, "  ⚠ SHIP/SLAP advertisement mint failures are backing off (paused backing off after failed advertisement mints, failure streak 3, next allowed 2027-01-15T10:00:00Z)\n")

	cfg.Node.PublicURL = "http://1.2.3.4:9333"
	assertAdvertDoctorRow(t, `{"fields":{"advertisable":false,"failure_streak":3,"next_allowed":"2027-01-15T10:00:00Z","paused_reason":"backing off after failed advertisement mints","public_url":"1.2.3.4:9333"},"id":"federation.advert_url","section":"federation","status":"warn","summary":"check needs attention"}`)
	assertAdvertDoctorCLI(t, cfg, "  ⚠ "+federation.HostingURLNotAdvertisableMessage+" (paused backing off after failed advertisement mints, failure streak 3, next allowed 2027-01-15T10:00:00Z)\n")

	cfg.Node.PublicURL = "https://h.example"
	f.advance(2 * mintTestInterval)
	if err := f.gate.Allow(); !errors.Is(err, errMintGated) {
		t.Fatalf("backoff refusal = %v", err)
	}
	assertAdvertDoctorRow(t, backoff)
	rt.advertMintGate = nil
	assertAdvertDoctorRow(t, `{"fields":{"advertisable":true,"failure_streak":0,"public_url":"h.example"},"id":"federation.advert_url","section":"federation","status":"ok","summary":"check passed"}`)
	assertAdvertDoctorCLI(t, cfg, "  ✓ SHIP/SLAP advertisement URL and mint gate are healthy\n")
}

func TestCLIDoctorAdvertSkipsWhenPublicationDisabled(t *testing.T) {
	cfg := &config.Config{}
	cfg.Node.PublicURL = "https://h.example"
	rt := &nodeRuntime{cfg: cfg, v3Eng: &engine.Engine{}}
	adminDoctorAdvertFor(t, rt.adminConfig().FederationAdvert)
	assertAdvertDoctorRow(t, `{"code":"not_applicable","id":"federation.advert_url","section":"federation","status":"skipped","summary":"check skipped"}`)
}

func TestCLIDoctorAdvertReportsCreditedUnconfirmedFunding(t *testing.T) {
	funding := openFundedAdvertWallet(t, 50_000, nil, false)
	dir := t.TempDir()
	p, verify, _ := newAdvertPosterFixture(t, dir, funding)
	adv := federation.NewAdvertiser(funding.wallet.Wallet(), "https://h.example", nil, nil, nil)
	adv.Automatic = openAutomaticAdverts(dir, p, funding.wallet, funding.key, verify)
	gate := newAdvertMintGate(dir, mintTestInterval, walletMintSources(funding.wallet), nil)
	limited := limitedAdvertiser{Advertiser: adv, mint: gate}
	if _, err := limited.CreateAdvertisements(oneAdvert); !errors.Is(err, wallet.ErrAdvertFundingUnconfirmed) {
		t.Fatalf("expected unconfirmed funding reason: %v", err)
	}
	cfg := &config.Config{}
	cfg.Node.PublicURL = adv.HostingURL
	cfg.Overlay.EnableGASPSync = true
	rt := &nodeRuntime{cfg: cfg, v3Eng: &engine.Engine{}, nodeWallet: funding.wallet, advertMintGate: gate}
	server := api.NewServer(api.ServerConfig{AuthToken: "token", Admin: rt.adminConfig(), Wallet: funding.wallet.Wallet()})
	req := httptest.NewRequest(http.MethodGet, "/admin/doctor", nil)
	req.Header.Set("X-Anvil-Auth", "token")
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, req)
	var report struct {
		Results []doctor.Result `json:"results"`
	}
	if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &report) != nil {
		t.Fatalf("doctor report: %d", response.Code)
	}
	for _, result := range report.Results {
		if result.ID == "wallet.balance" {
			if result.Fields["satoshis"] != float64(50_000) || result.Fields["unconfirmed_satoshis"] != float64(50_000) {
				t.Fatalf("wallet balance: %+v", result)
			}
			return
		}
	}
	t.Fatal("wallet balance row missing")
}
