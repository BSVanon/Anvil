package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/config"
)

func TestDoctorCountsEveryDeclaredReindexSuggestion(t *testing.T) {
	health := map[string]interface{}{
		"declared_reindex_suggested": []interface{}{"tm_alpha", "tm_beta", 3},
	}
	if issues := doctorDeclaredReindexSuggestions(health); issues != 2 {
		t.Fatalf("issues=%d", issues)
	}
}

func TestDoctorReadsDeclaredReindexCount(t *testing.T) {
	var issues int
	output := captureStdout(t, func() {
		issues = doctorDeclaredReindexSuggestions(map[string]interface{}{"declared_reindex_suggested": float64(2)})
	})
	if issues != 2 || !strings.Contains(output, "2 declared topic(s) need reindexing") {
		t.Fatalf("issues=%d output=%q", issues, output)
	}
}

func TestDoctorWarnsWhenNetworkAcceptedTopicHasNoBroadcaster(t *testing.T) {
	cfg := &config.Config{}
	cfg.Node.DataDir = t.TempDir()
	topics := filepath.Join(cfg.Node.DataDir, "topics")
	if err := os.MkdirAll(topics, 0o750); err != nil {
		t.Fatal(err)
	}
	declaration := strings.Replace(acceptanceDeclaration("51"), `"scan":"all_outputs"`, `"scan":"all_outputs","admit_on":"network_accepted"`, 1)
	if err := os.WriteFile(filepath.Join(topics, "tm_neutral.json"), []byte(declaration), 0o640); err != nil {
		t.Fatal(err)
	}
	var issues int
	output := captureStdout(t, func() { issues = doctorDeclaredTopicCheck(cfg) })
	if issues != 1 || !strings.Contains(output, "no broadcaster endpoint is configured") || !strings.Contains(output, "enable [arc]") {
		t.Fatalf("issues=%d output=%q", issues, output)
	}
}
