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
	"github.com/BSVanon/Anvil/internal/overlay/federation"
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
	output := captureStdout(t, func() { doctorAdvertChecks(cfg, true) })
	if !strings.Contains(output, federation.HostingURLNotAdvertisableMessage) || !strings.Contains(output, "failure streak 0") {
		t.Fatalf("invalid URL output = %q", output)
	}

	next := time.Date(2026, 12, 12, 18, 0, 0, 0, time.UTC)
	state = api.AdvertDoctorState{
		Advertising: true, PublicURL: "https://h.example", PausedReason: "backing off", FailureStreak: 3, NextAllowed: next,
	}
	output = captureStdout(t, func() { doctorAdvertChecks(cfg, true) })
	if !strings.Contains(output, "mint failures are backing off") || !strings.Contains(output, "failure streak 3") || !strings.Contains(output, next.Format(time.RFC3339)) {
		t.Fatalf("backoff output = %q", output)
	}

	state = api.AdvertDoctorState{Advertising: true, PublicURL: "https://h.example"}
	output = captureStdout(t, func() { doctorAdvertChecks(cfg, true) })
	if !strings.Contains(output, "✓ SHIP/SLAP advertisement URL and mint gate are healthy") {
		t.Fatalf("healthy output = %q", output)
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

func TestCLIDoctorAdvertRepairPause(t *testing.T) {
	const (
		healthy = `{"fields":{"advertisable":true,"failure_streak":0,"public_url":"h.example"},"id":"federation.advert_url","section":"federation","status":"ok","summary":"check passed"}`
		grace   = `{"fields":{"advertisable":true,"failure_streak":0,"paused_reason":"wallet repair active","public_url":"h.example"},"id":"federation.advert_url","section":"federation","status":"ok","summary":"check passed"}`
		paused  = `{"fields":{"advertisable":true,"failure_streak":0,"paused_reason":"wallet repair active","public_url":"h.example"},"id":"federation.advert_url","section":"federation","status":"warn","summary":"SHIP/SLAP advertisement mints are paused while the wallet repair runs"}`
	)
	setup := func(t *testing.T, publicURL string) (*mintFixture, *nodeRuntime) {
		f := newMintFixture(t, t.TempDir())
		cfg := &config.Config{}
		cfg.API.AuthToken = "token"
		cfg.Node.PublicURL = publicURL
		rt := &nodeRuntime{cfg: cfg, advertMintGate: f.gate}
		adminDoctorAdvertFor(t, rt.adminConfig().FederationAdvert)
		return f, rt
	}
	refuseForRepair := func(t *testing.T, f *mintFixture) {
		t.Helper()
		f.repair = true
		if err := f.gate.Allow(); !errors.Is(err, errMintGated) {
			t.Fatalf("repair refusal = %v", err)
		}
	}
	assertCLI := func(t *testing.T, rt *nodeRuntime, want string) {
		t.Helper()
		var code int
		out := captureStdout(t, func() { code = doctorAdvertChecks(rt.cfg, true) })
		if out != want || code != 0 {
			t.Errorf("advert doctor CLI = %q (exit %d), want %q (exit 0)", out, code, want)
		}
	}

	t.Run("exact grace boundary and first refusal", func(t *testing.T) {
		f, rt := setup(t, "https://h.example")
		refuseForRepair(t, f)
		f.advance(2*mintTestInterval - time.Nanosecond)
		assertAdvertDoctorRow(t, grace)
		assertCLI(t, rt, "  ✓ SHIP/SLAP advertisement URL and mint gate are healthy\n")
		refuseForRepair(t, f)
		f.advance(time.Nanosecond)
		assertCLI(t, rt, "  ⚠ SHIP/SLAP advertisement mints are paused while the wallet repair runs (paused wallet repair active, failure streak 0, next allowed <nil>)\n")
		assertAdvertDoctorRow(t, paused)
	})
	t.Run("repair must be active and next decision clears pause", func(t *testing.T) {
		f, _ := setup(t, "https://h.example")
		refuseForRepair(t, f)
		f.advance(2 * mintTestInterval)
		f.repair = false
		assertAdvertDoctorRow(t, healthy)
		if err := f.gate.Allow(); err != nil {
			t.Fatalf("mint after repair = %v", err)
		}
		assertAdvertDoctorRow(t, healthy)
		refuseForRepair(t, f)
		assertAdvertDoctorRow(t, grace)
		f.advance(2 * mintTestInterval)
		assertAdvertDoctorRow(t, paused)
	})
	t.Run("active repair without a refusal and after restart", func(t *testing.T) {
		f, rt := setup(t, "https://h.example")
		f.repair = true
		f.advance(2 * mintTestInterval)
		assertAdvertDoctorRow(t, grace)
		refuseForRepair(t, f)
		f.advance(2 * mintTestInterval)
		rt.advertMintGate = f.open()
		assertAdvertDoctorRow(t, grace)
	})
	t.Run("URL warning wins", func(t *testing.T) {
		f, rt := setup(t, "http://1.2.3.4:9333")
		refuseForRepair(t, f)
		f.advance(2 * mintTestInterval)
		assertAdvertDoctorRow(t, `{"fields":{"advertisable":false,"failure_streak":0,"paused_reason":"wallet repair active","public_url":"1.2.3.4:9333"},"id":"federation.advert_url","section":"federation","status":"warn","summary":"check needs attention"}`)
		assertCLI(t, rt, "  ⚠ "+federation.HostingURLNotAdvertisableMessage+" (paused wallet repair active, failure streak 0, next allowed <nil>)\n")
	})
	t.Run("backoff warning and repair precedence", func(t *testing.T) {
		f, rt := setup(t, "https://h.example")
		for range 3 {
			f.gate.RecordCreateFailure()
		}
		const backoff = `{"fields":{"advertisable":true,"failure_streak":3,"next_allowed":"2027-01-15T10:00:00Z","paused_reason":"backing off after failed advertisement mints","public_url":"h.example"},"id":"federation.advert_url","section":"federation","status":"warn","summary":"check needs attention"}`
		assertAdvertDoctorRow(t, backoff)
		assertCLI(t, rt, "  ⚠ SHIP/SLAP advertisement mint failures are backing off (paused backing off after failed advertisement mints, failure streak 3, next allowed 2027-01-15T10:00:00Z)\n")
		refuseForRepair(t, f)
		backoffDuringGrace := strings.Replace(backoff, "backing off after failed advertisement mints", "wallet repair active", 1)
		assertAdvertDoctorRow(t, backoffDuringGrace)
		assertCLI(t, rt, "  ⚠ SHIP/SLAP advertisement mint failures are backing off (paused wallet repair active, failure streak 3, next allowed 2027-01-15T10:00:00Z)\n")
		f.advance(2 * mintTestInterval)
		assertAdvertDoctorRow(t, `{"fields":{"advertisable":true,"failure_streak":3,"next_allowed":"2027-01-15T10:00:00Z","paused_reason":"wallet repair active","public_url":"h.example"},"id":"federation.advert_url","section":"federation","status":"warn","summary":"SHIP/SLAP advertisement mints are paused while the wallet repair runs"}`)
		f.repair = false
		if err := f.gate.Allow(); !errors.Is(err, errMintGated) {
			t.Fatalf("backoff refusal = %v", err)
		}
		refuseForRepair(t, f)
		assertAdvertDoctorRow(t, backoffDuringGrace)
	})
	t.Run("no repair or no gate", func(t *testing.T) {
		_, rt := setup(t, "https://h.example")
		assertAdvertDoctorRow(t, healthy)
		rt.advertMintGate = nil
		assertAdvertDoctorRow(t, healthy)
	})
}
