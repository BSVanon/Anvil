package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/api"
	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/goodneighbour"
)

// adminDoctorFor routes the CLI's operator-report fetch to a real API server.
func adminDoctorFor(t *testing.T, state *goodneighbour.State) {
	t.Helper()
	server := api.NewServer(api.ServerConfig{AuthToken: "token", Admin: api.AdminConfig{GoodNeighbour: state.Snapshot}})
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

func TestCLIDoctorGoodNeighbourLineIsRedForADuplicateAdvert(t *testing.T) {
	state := goodneighbour.NewState(goodneighbour.Limits{}, nil)
	state.SetDuplicateAdverts(1)
	adminDoctorFor(t, state)
	cfg := &config.Config{}
	cfg.API.AuthToken = "token"
	var issues int
	output := captureStdout(t, func() { issues = doctorGoodNeighbourChecks(cfg, true) })
	if issues != 1 || !strings.Contains(output, "✗ outbound traffic") || !strings.Contains(output, "duplicates 1") {
		t.Fatalf("issues=%d output=%q", issues, output)
	}

	clean := goodneighbour.NewState(goodneighbour.Limits{}, nil)
	adminDoctorFor(t, clean)
	output = captureStdout(t, func() { issues = doctorGoodNeighbourChecks(cfg, true) })
	if issues != 0 || !strings.Contains(output, "✓ outbound traffic") || strings.Contains(output, "repeated log lines were suppressed") {
		t.Fatalf("clean node: issues=%d output=%q", issues, output)
	}
}

func TestCLIDoctorGoodNeighbourFollowsRowStatus(t *testing.T) {
	output := captureStdout(t, func() {
		issues := printGoodNeighbourResults([]doctor.Result{
			{ID: "good_neighbour.outbound", Section: "good_neighbour", Status: doctor.StatusSkipped, Code: doctor.CodeNotConfigured},
			{ID: "good_neighbour.repeated_logs", Section: "good_neighbour", Status: doctor.StatusSkipped, Code: doctor.CodeNotConfigured},
		})
		if issues != 0 {
			t.Errorf("issues=%d", issues)
		}
	})
	if strings.Contains(output, "within the good neighbour limits") || strings.Contains(output, "repeated log") || !strings.Contains(output, "not checked") {
		t.Fatalf("skipped rows printed wrongly: %q", output)
	}
}

func TestDoctorListsTopTenRepeatedTemplatesAndWarnsOnSuppression(t *testing.T) {
	repeats := goodneighbour.NewRepeatHandler(slog.NewTextHandler(&bytes.Buffer{}, nil), 1)
	logger := slog.New(repeats)
	for i := 0; i < 12; i++ {
		for n := 0; n < 3; n++ {
			logger.Info(fmt.Sprintf("repeated problem %c", 'a'+i))
		}
	}
	state := goodneighbour.NewState(goodneighbour.Limits{}, repeats)
	adminDoctorFor(t, state)
	cfg := &config.Config{}
	cfg.API.AuthToken = "token"
	output := captureStdout(t, func() { doctorGoodNeighbourChecks(cfg, true) })
	if got := strings.Count(output, "repeated problem"); got != 10 {
		t.Fatalf("listed %d templates, want 10: %s", got, output)
	}
	if !strings.Contains(output, "⚠ repeated log line") {
		t.Fatalf("suppressed repeats did not warn: %s", output)
	}

	server := api.NewServer(api.ServerConfig{AuthToken: "token", Admin: api.AdminConfig{GoodNeighbour: state.Snapshot}})
	req := httptest.NewRequest(http.MethodGet, "/admin/doctor", nil)
	req.Header.Set("X-Anvil-Auth", "token")
	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, req)
	var body struct {
		Results []doctor.Result `json:"results"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	listed := 0
	for _, result := range body.Results {
		if result.ID == "good_neighbour.repeated_logs" && result.Fields["template"] != nil {
			listed++
		}
	}
	if listed != 10 {
		t.Fatalf("/admin/doctor listed %d templates, want 10", listed)
	}
}
