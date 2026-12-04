package main

import (
	"bytes"
	"encoding/json"
	"log"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/api"
	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/goodneighbour"
)

func TestInstalledStandardLogSuppressionReachesAdminSurfaces(t *testing.T) {
	previousSlog := slog.Default()
	previousWriter, previousFlags, previousPrefix := log.Writer(), log.Flags(), log.Prefix()
	var output bytes.Buffer
	log.SetOutput(&output)
	log.SetFlags(0)
	log.SetPrefix("")
	_, repeats := installEngineLog(1)
	t.Cleanup(func() {
		slog.SetDefault(previousSlog)
		log.SetOutput(previousWriter)
		log.SetFlags(previousFlags)
		log.SetPrefix(previousPrefix)
	})

	log.Printf("retry item %d", 101)
	log.Printf("retry item %d", 202)
	if got := strings.Count(output.String(), "retry item 101"); got != 1 || strings.Contains(output.String(), "retry item 202") {
		t.Fatalf("written standard lines=%d, want 1: %s", got, output.String())
	}

	state := goodneighbour.NewState(goodneighbour.Limits{}, repeats)
	server := api.NewServer(api.ServerConfig{AuthToken: "token", Admin: api.AdminConfig{GoodNeighbour: state.Snapshot}})
	request := func(path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("X-Anvil-Auth", "token")
		recorder := httptest.NewRecorder()
		server.Handler().ServeHTTP(recorder, req)
		return recorder
	}

	node := request("/admin/node")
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

	report := request("/admin/doctor")
	var reportBody struct {
		Results []doctor.Result `json:"results"`
	}
	if report.Code != http.StatusOK || json.Unmarshal(report.Body.Bytes(), &reportBody) != nil {
		t.Fatalf("admin doctor=%d %s", report.Code, report.Body.String())
	}
	for _, result := range reportBody.Results {
		if result.ID == "good_neighbour.repeated_logs" && result.Status == doctor.StatusWarn {
			return
		}
	}
	t.Fatal("doctor did not warn about repeated standard log lines")
}

func TestInstalledStandardLogKeepsValuesAndOneTimestamp(t *testing.T) {
	previousSlog := slog.Default()
	previousWriter, previousFlags, previousPrefix := log.Writer(), log.Flags(), log.Prefix()
	var output bytes.Buffer
	log.SetOutput(&output)
	log.SetFlags(log.LstdFlags)
	t.Cleanup(func() {
		slog.SetDefault(previousSlog)
		log.SetOutput(previousWriter)
		log.SetFlags(previousFlags)
		log.SetPrefix(previousPrefix)
	})
	installEngineLog(20)

	txid := strings.Repeat("ab", 32)
	log.Printf("header store opened at height %d tx %s listen :%d node %q", 905123, txid, 8333, "alpha")
	got := output.String()
	for _, want := range []string{"height 905123", txid, ":8333", `\"alpha\"`} {
		if !strings.Contains(got, want) {
			t.Fatalf("value %q missing from output: %s", want, got)
		}
	}
	if strings.Contains(got, "?") || strings.Contains(got, "/") {
		t.Fatalf("line was scrubbed or carries a second timestamp: %s", got)
	}
}
