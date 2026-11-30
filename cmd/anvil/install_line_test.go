package main

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/config"
)

func TestDocumentedUnattendedGatewayAssignmentsReachGuidedDeploy(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "docs", "operator", "install.md"))
	if err != nil {
		t.Fatal(err)
	}
	var installLine string
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.Contains(line, "ANVIL_UNATTENDED=1") && strings.Contains(line, "api.operator_keys") {
			installLine = line
			break
		}
	}
	if installLine == "" {
		t.Fatal("documented unattended gateway line not found")
	}
	matches := regexp.MustCompile(`--set (?:'([^']+)'|([^ ]+))`).FindAllStringSubmatch(installLine, -1)
	if len(matches) != 2 {
		t.Fatalf("documented assignments = %v, want operator_keys and tx_folder", matches)
	}
	root := t.TempDir()
	args := guidedTempArgs(root)
	for _, match := range matches {
		assignment := match[1]
		if assignment == "" {
			assignment = match[2]
		}
		args = append(args, "--set", assignment)
	}
	out, err := runGuidedProcess(t, root, map[string]string{
		"ANVIL_UNATTENDED": "1", "ANVIL_MODE": "gateway", "ANVIL_API_HOST": "gateway.example.invalid",
	}, args, true, nil)
	if err != nil {
		t.Fatalf("documented gateway assignments: %v\n%s", err, out)
	}
	cfg, err := config.Load(filepath.Join(root, "etc", "node-a.toml"))
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.API.OperatorKeys) != 1 || cfg.API.OperatorKeys[0] != "0279be667ef9dcbbac55a06295ce870b07029bfcdb2dce28d959f2815b16f81798" {
		t.Fatalf("operator keys = %v", cfg.API.OperatorKeys)
	}
	if cfg.Content.TxFolder != "/var/lib/anvil/tx" {
		t.Fatalf("tx_folder = %q, want documented value", cfg.Content.TxFolder)
	}
}
