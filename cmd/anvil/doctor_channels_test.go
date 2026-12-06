package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/api"
	"github.com/BSVanon/Anvil/internal/config"
)

// The CLI doctor's Channels section prints the node's structured channel
// rows: skipped with channels off, and with channels on the scheduler row
// warns when no scheduler runs while the count rows pass on a quiet node.
func TestDoctorChannelsChecksPrintTheNodeRows(t *testing.T) {
	cfg := &config.Config{}
	cfg.Channels.Enabled = false
	var issues int
	output := captureStdout(t, func() { issues = doctorChannelsChecks(cfg, true) })
	if issues != 0 || !strings.Contains(output, "channels: off (skipped)") {
		t.Fatalf("channels off: issues=%d output=%q", issues, output)
	}
	cfg.Channels.Enabled = true
	cfg.API.AuthToken = "token"
	cfg.Node.APIListen = "127.0.0.1:9333"
	output = captureStdout(t, func() { issues = doctorChannelsChecks(cfg, false) })
	if issues != 0 || !strings.Contains(output, "channels: API not answering (skipped)") {
		t.Fatalf("API down: issues=%d output=%q", issues, output)
	}

	service, _ := channelsCLIService(t, filepath.Join(t.TempDir(), "data"))
	server := api.NewServer(api.ServerConfig{AuthToken: "token"})
	t.Cleanup(server.Close)
	server.SetChannels(service)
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

	output = captureStdout(t, func() { issues = doctorChannelsChecks(cfg, true) })
	assertContainsAll(t, "quiet node", output, []string{
		"⚠ channel close scheduler is not running; due closes wait",
		"✓ no channel close is overdue",
		"✓ no channel close is near its refund lock unconfirmed",
		"✓ every channel record is durable",
		"✓ no channel awaits a proof recheck",
	})
	if issues != 0 {
		t.Fatalf("channel findings are warnings, issues=%d", issues)
	}
	doctorReportAdminGet = func(string, string) map[string]interface{} { return nil }
	output = captureStdout(t, func() { doctorChannelsChecks(cfg, true) })
	if !strings.Contains(output, "channels: operator doctor report unavailable (skipped)") {
		t.Fatalf("report unavailable: %q", output)
	}
}
