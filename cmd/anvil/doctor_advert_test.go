package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/api"
	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/overlay/federation"
)

func adminDoctorAdvertFor(t *testing.T, state api.AdvertDoctorState) {
	t.Helper()
	server := api.NewServer(api.ServerConfig{AuthToken: "token", Admin: api.AdminConfig{
		FederationAdvert: func() api.AdvertDoctorState { return state },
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
	adminDoctorAdvertFor(t, api.AdvertDoctorState{Advertising: true, PublicURL: "http://1.2.3.4:9333"})
	output := captureStdout(t, func() { doctorAdvertChecks(cfg, true) })
	if !strings.Contains(output, federation.HostingURLNotAdvertisableMessage) || !strings.Contains(output, "failure streak 0") {
		t.Fatalf("invalid URL output = %q", output)
	}

	next := time.Date(2026, 12, 12, 18, 0, 0, 0, time.UTC)
	adminDoctorAdvertFor(t, api.AdvertDoctorState{
		Advertising: true, PublicURL: "https://h.example", PausedReason: "backing off", FailureStreak: 3, NextAllowed: next,
	})
	output = captureStdout(t, func() { doctorAdvertChecks(cfg, true) })
	if !strings.Contains(output, "mint failures are backing off") || !strings.Contains(output, "failure streak 3") || !strings.Contains(output, next.Format(time.RFC3339)) {
		t.Fatalf("backoff output = %q", output)
	}

	adminDoctorAdvertFor(t, api.AdvertDoctorState{Advertising: true, PublicURL: "https://h.example"})
	output = captureStdout(t, func() { doctorAdvertChecks(cfg, true) })
	if !strings.Contains(output, "✓ SHIP/SLAP advertisement URL and mint gate are healthy") {
		t.Fatalf("healthy output = %q", output)
	}
}
