package api

import (
	"bytes"
	"encoding/json"
	"log"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/goodneighbour"
)

func TestStandardLogSuppressionAppearsOnAdminNodeAndDoctor(t *testing.T) {
	var output bytes.Buffer
	repeats := goodneighbour.NewRepeatHandler(slog.NewTextHandler(&output, nil), 1)
	standard := log.New(goodneighbour.NewStandardLogWriter(slog.New(repeats)), "", 0)
	standard.Printf("retry item %d", 101)
	standard.Printf("retry item %d", 202)
	if got := strings.Count(output.String(), "retry item 101"); got != 1 || strings.Contains(output.String(), "retry item 202") {
		t.Fatalf("written standard lines=%d, want 1: %s", got, output.String())
	}

	state := goodneighbour.NewState(goodneighbour.Limits{}, repeats)
	srv := NewServer(ServerConfig{AuthToken: "token", Admin: AdminConfig{GoodNeighbour: state.Snapshot}})
	node := tokenAdminRequest(srv, http.MethodGet, "/admin/node", "token", "")
	var nodeBody struct {
		GoodNeighbour goodneighbour.Snapshot `json:"good_neighbour"`
	}
	if node.Code != http.StatusOK || json.Unmarshal(node.Body.Bytes(), &nodeBody) != nil {
		t.Fatalf("admin node=%d %s", node.Code, node.Body.String())
	}
	lines := nodeBody.GoodNeighbour.RepeatedTemplates
	if len(lines) != 1 || lines[0].Template != "retry item ?" || lines[0].Count != 2 {
		t.Fatalf("admin repeated templates=%+v", lines)
	}

	report := tokenAdminRequest(srv, http.MethodGet, "/admin/doctor", "token", "")
	var reportBody struct {
		Results []doctor.Result `json:"results"`
	}
	if report.Code != http.StatusOK || json.Unmarshal(report.Body.Bytes(), &reportBody) != nil {
		t.Fatalf("admin doctor=%d %s", report.Code, report.Body.String())
	}
	assertDoctorStatus(t, reportBody.Results, "good_neighbour.repeated_logs", doctor.StatusWarn)
}

func TestAdminDoctorFailsAtRemoteRefusalThreshold(t *testing.T) {
	state := goodneighbour.NewState(goodneighbour.Limits{SendsPerHostPerMinute: 100, RefusalAlertPercent: 50}, nil)
	for i := 0; i < 40; i++ {
		state.AllowOverlaySend("peer.example", false)
		if i < 20 {
			state.RecordOverlayRefusal("peer.example")
		}
	}
	srv := NewServer(ServerConfig{Admin: AdminConfig{GoodNeighbour: state.Snapshot}})
	result := doctorResultByID(t, srv.adminDoctorGoodNeighbourResults(), "good_neighbour.outbound")
	if result.Status != doctor.StatusFail || result.Fields["refusal_alert"] != true {
		t.Fatalf("refusal doctor result=%+v", result)
	}
}

func TestAdminDoctorWarnsOnlyWhenRepeatedLogsWereSuppressed(t *testing.T) {
	repeats := goodneighbour.NewRepeatHandler(slog.NewTextHandler(&bytes.Buffer{}, nil), 20)
	logger := slog.New(repeats)
	logger.Info("startup line")
	logger.Info("ordinary repeat")
	logger.Info("ordinary repeat")
	state := goodneighbour.NewState(goodneighbour.Limits{}, repeats)
	srv := NewServer(ServerConfig{Admin: AdminConfig{GoodNeighbour: state.Snapshot}})
	for _, result := range srv.adminDoctorGoodNeighbourResults() {
		if result.ID == "good_neighbour.repeated_logs" {
			t.Fatalf("unsuppressed logs produced doctor warning: %+v", result)
		}
	}
}
