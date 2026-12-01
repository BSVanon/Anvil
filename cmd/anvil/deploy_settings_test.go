package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/config"
)

func TestDeployAssignmentsApplyInOrderAndValidate(t *testing.T) {
	rendered := renderConfig("a", t.TempDir(), "", "node", "https://node.example.invalid", t.TempDir())
	assignments := deployAssignments("content.serve=off\napi.rate_limit=25\n", []string{"content.serve=all", "content.cache_max_bytes=131072"})
	got, err := applyDeployAssignments(rendered, assignments)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Parse([]byte(got))
	if err != nil {
		t.Fatalf("rendered config does not parse: %v\n%s", err, got)
	}
	if cfg.Content.Serve != "all" || cfg.API.RateLimit != 25 || cfg.Content.CacheMaxBytes != 131072 {
		t.Fatalf("settings not applied: serve=%q rate_limit=%d cache_max_bytes=%d", cfg.Content.Serve, cfg.API.RateLimit, cfg.Content.CacheMaxBytes)
	}
}

func TestDeployAssignmentsRejectInvalidRenderedConfig(t *testing.T) {
	rendered := renderConfig("a", t.TempDir(), "", "node", "https://node.example.invalid", t.TempDir())
	if _, err := applyDeployAssignments(rendered, []string{"content.serve=not-a-mode"}); err == nil {
		t.Fatal("invalid --set value was accepted")
	}
}

func TestDeployAssignmentReceiveOnlyMeshClassOmitsExposureAndReloadsPrivate(t *testing.T) {
	rendered := renderConfig("a", t.TempDir(), "", "node", "https://node.example.invalid", t.TempDir())
	peer := "0231600bb272175e990e1639cba5c8f0a8e8c820c7c1b446d2301b0950957f9f66"
	assignment := `mesh.classes=[{name="receive", peers=["` + peer + `"], receive_topics=["app:"]}]`
	got, err := applyDeployAssignments(rendered, []string{assignment})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(got, "exposure = \"\"") {
		t.Fatalf("install rendering includes empty exposure: %s", got)
	}
	cfg, err := config.Parse([]byte(got))
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.Mesh.Classes[0].Exposure; got != "private" {
		t.Fatalf("reloaded exposure = %q, want private", got)
	}
}

func TestRenderConfigEscapesStandardTemplateInputs(t *testing.T) {
	wantName := `node "quoted"`
	wantSeed := `wss://seed.example.invalid/path/"quoted"`
	wantURL := `https://node.example.invalid/path/"quoted"`
	rendered := renderConfig("a", t.TempDir(), wantSeed, wantName, wantURL, t.TempDir())
	cfg, err := config.Parse([]byte(rendered))
	if err != nil {
		t.Fatalf("escaped template is invalid TOML: %v\n%s", err, rendered)
	}
	if cfg.Node.Name != wantName || cfg.Node.PublicURL != wantURL {
		t.Fatalf("escaped values changed: name=%q public_url=%q", cfg.Node.Name, cfg.Node.PublicURL)
	}
	if !strings.Contains(rendered, `seeds = ["wss://seed.example.invalid/path/\"quoted\""]`) {
		t.Fatalf("seed was not escaped in rendered TOML:\n%s", rendered)
	}
}

func TestDeploySettingsExistingInstallIsWriteOnce(t *testing.T) {
	root := t.TempDir()
	configDir := filepath.Join(root, "config")
	if err := os.MkdirAll(configDir, 0755); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(configDir, "node-a.toml")
	wantConfig := []byte("# existing config stays byte-identical\n")
	if err := os.WriteFile(configPath, wantConfig, 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configDir, "node-a.env"), []byte("existing env\n"), 0600); err != nil {
		t.Fatal(err)
	}
	unitPath := filepath.Join(root, "anvil-a.service")
	wantUnit := []byte("existing unit\n")
	if err := os.WriteFile(unitPath, wantUnit, 0644); err != nil {
		t.Fatal(err)
	}
	effectiveDir := filepath.Join(root, "assigned-data")
	defaultDir := filepath.Join(root, "default-data")
	plan, err := resolveDeployPlan("standard", "a", configDir, defaultDir, root, "", "node", "https://node.example.invalid", "", gatewayDeployArgs{}, []string{"node.data_dir=" + effectiveDir})
	if err != nil {
		t.Fatal(err)
	}
	plan.unitPath = unitPath
	out := captureStdout(t, func() {
		plans := pendingDeployPlans([]deployPlan{plan}, configDir)
		preflightDeployPlans(plans, configDir, false)
		for _, plan := range plans {
			deployResolvedPlan(plan, configDir, false)
		}
	})
	if !strings.Contains(out, "already installed; use `sudo anvil config set`") {
		t.Fatalf("write-once message = %q", out)
	}
	for path, want := range map[string][]byte{configPath: wantConfig, unitPath: wantUnit} {
		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != string(want) {
			t.Fatalf("%s changed: %q", path, got)
		}
	}
	for _, path := range []string{effectiveDir, defaultDir} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("data directory %s was touched: %v", path, err)
		}
	}
}

func TestDeployGatewayRealWriteKeepsGatewaySuffix(t *testing.T) {
	stubDeployOwnership(t, nil)
	root := t.TempDir()
	configDir := filepath.Join(root, "config")
	if err := os.MkdirAll(configDir, 0755); err != nil {
		t.Fatal(err)
	}
	plan, err := resolveDeployPlan("gateway", "a", configDir, filepath.Join(root, "data"), root, "", "gateway", "", "gateway.example.invalid", gatewayDeployArgs{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	plan.unitPath = filepath.Join(root, "anvil-a.service")
	out := captureStdout(t, func() {
		deployResolvedPlan(plan, configDir, false)
	})
	want := "  wrote " + filepath.Join(configDir, "node-a.toml") + " (gateway)\n"
	if !strings.Contains(out, want) {
		t.Fatalf("gateway write output = %q, want line %q", out, want)
	}
}

func TestDeployDataDirectoryAssignmentDrivesUnitAndPreflight(t *testing.T) {
	stubDeployOwnership(t, nil)
	root := t.TempDir()
	configDir := filepath.Join(root, "config")
	if err := os.MkdirAll(configDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configDir, "node-a.env"), []byte("existing\n"), 0600); err != nil {
		t.Fatal(err)
	}
	effectiveDir := filepath.Join(root, "effective-data")
	plan, err := resolveDeployPlan("standard", "a", configDir, filepath.Join(root, "default-data"), root, "", "node", "https://node.example.invalid", "", gatewayDeployArgs{}, []string{"node.data_dir=" + effectiveDir})
	if err != nil {
		t.Fatal(err)
	}
	if plan.dataDir != effectiveDir || !strings.Contains(plan.unitContent, "ReadWritePaths="+effectiveDir+"\n") {
		t.Fatalf("effective data dir = %q\nunit:\n%s", plan.dataDir, plan.unitContent)
	}
	preflightDeployPlans([]deployPlan{plan}, configDir, false)
	if _, err := os.Stat(filepath.Join(effectiveDir, "headers")); err != nil {
		t.Fatalf("effective data directory was not prepared: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "default-data", "headers")); !os.IsNotExist(err) {
		t.Fatalf("default data directory was prepared instead: %v", err)
	}
}

func TestGatewayDeployPlanAppliesSettingsBeforeRendering(t *testing.T) {
	dir := t.TempDir()
	plan, err := resolveDeployPlan("gateway", "a", dir, filepath.Join(dir, "data"), dir, "", "gateway", "", "gateway.example.invalid", gatewayDeployArgs{}, []string{"api.rate_limit=77"})
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Parse([]byte(plan.configContent))
	if err != nil {
		t.Fatal(err)
	}
	if !plan.gateway || cfg.Node.Mode != "gateway" || cfg.API.RateLimit != 77 {
		t.Fatalf("gateway plan = gateway:%v mode:%q rate:%d", plan.gateway, cfg.Node.Mode, cfg.API.RateLimit)
	}
	if !strings.Contains(plan.unitContent, gatewayCapabilityAmbient) {
		t.Fatal("gateway plan did not render the gateway unit")
	}
}
