package main

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	bsvscript "github.com/bsv-blockchain/go-sdk/script"

	"github.com/BSVanon/Anvil/internal/chainnet"
	"github.com/BSVanon/Anvil/internal/config"
)

const guidedTestWIF = "KwDiBf89QgGbjEhKnhXJuH7LrciVrZi3qYjgd9M7rFU74sHUHy8S"

func TestGuidedPipedStdinUsesOnlyOpenedTerminal(t *testing.T) {
	stdinRead, stdinWrite, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer stdinRead.Close()
	if _, err := stdinWrite.WriteString("unrelated piped bytes\n"); err != nil {
		t.Fatal(err)
	}
	stdinWrite.Close()
	oldStdin, oldOpen := os.Stdin, openGuidedTerminal
	os.Stdin = stdinRead
	t.Cleanup(func() { os.Stdin, openGuidedTerminal = oldStdin, oldOpen })
	tty := &guidedMemoryTTY{input: strings.NewReader("\n1\n")}
	openGuidedTerminal = func() (io.ReadWriteCloser, error) { return tty, nil }
	deps, closeTTY, err := productionGuidedDeps()
	if err != nil {
		t.Fatal(err)
	}
	defer closeTTY()
	if _, err := collectGuidedAnswers(&deps); err != nil {
		t.Fatal(err)
	}
	left, err := io.ReadAll(os.Stdin)
	if err != nil || string(left) != "unrelated piped bytes\n" {
		t.Fatalf("stdin was consumed: bytes=%q error=%v", left, err)
	}
}

type guidedMemoryTTY struct {
	input  io.Reader
	output bytes.Buffer
}

func (tty *guidedMemoryTTY) Read(p []byte) (int, error)  { return tty.input.Read(p) }
func (tty *guidedMemoryTTY) Write(p []byte) (int, error) { return tty.output.Write(p) }
func (tty *guidedMemoryTTY) Close() error                { return nil }

func TestGuidedSettingsReachWrittenPlan(t *testing.T) {
	root := t.TempDir()
	args := guidedTempArgs(root, "--set", "content.serve=scoped")
	env := map[string]string{"ANVIL_UNATTENDED": "1", "ANVIL_MODE": "standard", "ANVIL_SET": "api.rate_limit=77"}
	out, err := runGuidedProcess(t, root, env, args, true, nil)
	if err != nil {
		t.Fatalf("settings guided deploy: %v\n%s", err, out)
	}
	written, err := os.ReadFile(filepath.Join(root, "etc", "node-a.toml"))
	if err != nil {
		t.Fatal(err)
	}
	statusAddress, err := os.ReadFile(filepath.Join(root, "status-address"))
	if err != nil {
		t.Fatal(err)
	}
	_, port, err := net.SplitHostPort(string(statusAddress))
	if err != nil {
		t.Fatal(err)
	}
	assertContainsAll(t, "written config", string(written), []string{`serve = "scoped"`, "rate_limit = 77", `api_listen = "` + string(statusAddress) + `"`})
	assertContainsAll(t, "resolved endpoint output", out, []string{"http://" + string(statusAddress) + "/status", "sudo ufw allow " + port + "/tcp"})
}

func TestGuidedWIFSentinelNeverAppearsInAllOutput(t *testing.T) {
	root := t.TempDir()
	configDir := filepath.Join(root, "etc")
	if err := os.MkdirAll(configDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configDir, "node-a.env"), []byte("ANVIL_IDENTITY_WIF="+guidedTestWIF+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := runGuidedProcess(t, root, map[string]string{"ANVIL_UNATTENDED": "1", "ANVIL_MODE": "gateway", "ANVIL_API_HOST": "gateway.example.invalid"}, guidedTempArgs(root), true, nil)
	if err != nil {
		t.Fatalf("guided deploy: %v\n%s", err, out)
	}
	if strings.Contains(out, guidedTestWIF) {
		t.Fatal("captured stdout/stderr contained the env-file WIF sentinel")
	}
	if strings.Contains(out, "=== Anvil Deploy ===") {
		t.Fatal("successful production deploy output was not kept quiet")
	}
}

func TestGuidedWIFSentinelNeverAppearsOnDeployError(t *testing.T) {
	errorRoot := t.TempDir()
	errorConfig := filepath.Join(errorRoot, "etc")
	if err := os.MkdirAll(errorConfig, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(errorConfig, "node-a.env"), []byte("ANVIL_IDENTITY_WIF="+guidedTestWIF+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	errorOut, errorRun := runGuidedProcess(t, errorRoot, map[string]string{"ANVIL_TEST_GUIDED_FAIL_BINARY": "1", "ANVIL_UNATTENDED": "1", "ANVIL_MODE": "standard"}, guidedTempArgs(errorRoot), true, nil)
	if errorRun == nil || !strings.Contains(errorOut, "injected binary copy failure") || !strings.Contains(errorOut, "=== Anvil Deploy ===") {
		t.Fatalf("guided deploy failure was not loud: %v\n%s", errorRun, errorOut)
	}
	if strings.Contains(errorOut, "✓ Binary downloaded and installed") {
		t.Fatal("binary completion tick printed before the injected copy failure")
	}
	if strings.Contains(errorOut, guidedTestWIF) {
		t.Fatal("guided error stdout/stderr contained the env-file WIF sentinel")
	}
}

func TestGuidedIdentityErrorsArePathOnly(t *testing.T) {
	root := t.TempDir()
	missing := filepath.Join(root, "missing.env")
	if _, _, err := guidedIdentity(missing, chainnet.Mainnet); err == nil || !strings.Contains(err.Error(), missing) {
		t.Fatalf("missing-file error=%v", err)
	}
	path := filepath.Join(root, "node-a.env")
	secret := "SECRET_PARSER_INPUT_MUST_NOT_LEAK"
	if err := os.WriteFile(path, []byte("ANVIL_IDENTITY_WIF="+secret+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, _, err := guidedIdentity(path, chainnet.Mainnet)
	if err == nil || !strings.Contains(err.Error(), path) || strings.Contains(err.Error(), secret) {
		t.Fatalf("unsafe identity error=%v", err)
	}
	if err := os.WriteFile(path, []byte("ANVIL_IDENTITY_WIF="+guidedTestWIF+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	oldDerive := guidedAddressFromPublicKey
	guidedAddressFromPublicKey = func(*ec.PublicKey, bool) (*bsvscript.Address, error) {
		return nil, errors.New("SECRET_DERIVATION_ERROR")
	}
	t.Cleanup(func() { guidedAddressFromPublicKey = oldDerive })
	_, _, err = guidedIdentity(path, chainnet.Mainnet)
	if err == nil || !strings.Contains(err.Error(), path) || strings.Contains(err.Error(), "SECRET_DERIVATION_ERROR") {
		t.Fatalf("unsafe address-derivation error=%v", err)
	}
}

func TestGuidedRejectsDryRunAndOtherNodes(t *testing.T) {
	for _, test := range []struct {
		args []string
		want string
	}{
		{[]string{"--dry-run"}, "does not support --dry-run"},
		{[]string{"--nodes", "b"}, "only --nodes a"},
		{[]string{"--nodes", "a", "--nodes", "b"}, "--nodes may be specified only once"},
		{[]string{"--config-dir", "/tmp/one", "--config-dir", "/tmp/two"}, "--config-dir may be specified only once"},
		{[]string{"--config-dir", "/one", "-config-dir", "/two"}, "--config-dir may be specified only once"},
	} {
		out, err := runGuidedProcess(t, t.TempDir(), nil, test.args, true, nil)
		if err == nil || !strings.Contains(out, test.want) {
			t.Fatalf("args=%v error=%v output=%s", test.args, err, out)
		}
	}
}

func TestGuidedStandardAndGatewaySeedRendering(t *testing.T) {
	t.Setenv("ANVIL_SET", "")
	standardDeps := guidedDeps{out: io.Discard, env: mapEnv(map[string]string{"ANVIL_UNATTENDED": "1", "ANVIL_MODE": "standard"})}
	standard, err := collectGuidedAnswers(&standardDeps)
	if err != nil {
		t.Fatal(err)
	}
	standardOptions, err := applyGuidedAnswers(parseDeployOptions([]string{"--name", "seed-test", "--public-url", "http://8.8.8.8:9333"}), standard, false)
	if err != nil {
		t.Fatal(err)
	}
	_, standardPlans := resolveDeployOptions(standardOptions)
	standardConfig, err := config.Parse([]byte(standardPlans[0].configContent))
	if err != nil {
		t.Fatal(err)
	}
	if len(standardConfig.Mesh.Seeds) != 1 || standardConfig.Mesh.Seeds[0] != config.DefaultMeshSeed {
		t.Fatalf("standard seeds=%v, want [%s]", standardConfig.Mesh.Seeds, config.DefaultMeshSeed)
	}

	gatewayDeps := guidedDeps{out: io.Discard, env: mapEnv(map[string]string{"ANVIL_UNATTENDED": "1", "ANVIL_MODE": "gateway", "ANVIL_API_HOST": "gateway.example.invalid", "ANVIL_SEED": config.DefaultMeshSeed})}
	gateway, err := collectGuidedAnswers(&gatewayDeps)
	if err != nil {
		t.Fatal(err)
	}
	gatewayOptions, err := applyGuidedAnswers(parseDeployOptions([]string{"--name", "seed-test"}), gateway, false)
	if err != nil {
		t.Fatal(err)
	}
	_, gatewayPlans := resolveDeployOptions(gatewayOptions)
	gatewayConfig, err := config.Parse([]byte(gatewayPlans[0].configContent))
	if err != nil {
		t.Fatal(err)
	}
	if len(gatewayConfig.Mesh.Seeds) != 0 {
		t.Fatalf("gateway seeds=%v, want none", gatewayConfig.Mesh.Seeds)
	}
}

func mapEnv(values map[string]string) func(string) string {
	return func(name string) string { return values[name] }
}

func TestGuidedIdentityAcknowledgementAcceptsOnlySavedCases(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "node-a.env"), []byte("ANVIL_IDENTITY_WIF="+guidedTestWIF+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	out := new(bytes.Buffer)
	deps := guidedDeps{in: bufio.NewReader(strings.NewReader("Saved\nSAVED\n")), out: out, env: mapEnv(nil), terminal: true, poll: func(string, time.Duration) (int, error) { return 0, errors.New("not ready") }, sleep: func(time.Duration) {}, maxWait: 0}
	layout := guidedLayout{configPath: filepath.Join(root, "node-a.toml"), envPath: filepath.Join(root, "node-a.env"), statusURL: "http://127.0.0.1:9333/status", displayStatus: "http://127.0.0.1:9333/status", apiBase: "http://127.0.0.1:9333", explorerHost: "8.8.8.7", meshPort: "8333", apiPort: "9333"}
	if err := showGuidedAfterDeploy(deps, guidedAnswers{mode: "gateway"}, layout); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "then type SAVED to continue") {
		t.Fatal("mixed-case Saved was incorrectly accepted")
	}
}

func TestGuidedScreenParityKeyLines(t *testing.T) {
	layout := guidedLayout{configPath: "/etc/anvil/node-a.toml", envPath: "/etc/anvil/node-a.env", statusURL: "http://127.0.0.1:9333/status", displayStatus: "http://127.0.0.1:9333/status", apiBase: "http://127.0.0.1:9333", explorerHost: "8.8.8.7", meshPort: "8333", apiPort: "9333"}
	outputs := map[string]struct {
		text  string
		lines []string
	}{}
	buf := new(bytes.Buffer)
	deps := guidedDeps{out: buf, env: mapEnv(nil), sleep: func(time.Duration) {}}
	showWelcome(deps)
	outputs["welcome"] = struct {
		text  string
		lines []string
	}{buf.String(), []string{"BSV SPV Node · x402 Payments · Mesh", "about 3 minutes", "Download the Anvil binary (with checksum verification)", "A standard node needs about 1,000,000 satoshis (~$0.50 USD) in its wallet; a gateway needs none."}}
	buf.Reset()
	showNodeType(deps)
	outputs["node type"] = struct {
		text  string
		lines []string
	}{buf.String(), []string{"Node type:", "1) Standard (default)", "2) Gateway"}}
	buf.Reset()
	showInstallStart(deps)
	showInstallComplete(deps, "/etc/anvil")
	outputs["install"] = struct {
		text  string
		lines []string
	}{buf.String(), []string{"STEP 1 of 4: Installing Anvil", "Binary downloaded and installed", "Generating identity and configuring services", "Identity generated", "Config written to /etc/anvil/", "Systemd service created and started", "Installation complete"}}
	buf.Reset()
	showIdentity(deps, layout.envPath, "public-identity", false)
	outputs["identity"] = struct {
		text  string
		lines []string
	}{buf.String(), []string{"STEP 2 of 4: Your Node Identity", "BACK UP THIS PRIVATE KEY NOW", "reads it from there on every start", "password manager or an offline note", "sudo cat /etc/anvil/node-a.env", "cannot be recovered", "Public identity: public-identity"}}
	buf.Reset()
	showFunding(deps, layout.configPath, "1FundingAddress")
	outputs["funding"] = struct {
		text  string
		lines []string
	}{buf.String(), []string{"STEP 3 of 4: Fund Your Node", "1,000,000 satoshis", "about $0.50 USD", "1FundingAddress", "wait for 1 confirmation", "syncing block headers", "show you the progress next"}}
	buf.Reset()
	showHeaderProgress(guidedDeps{out: buf, poll: func(string, time.Duration) (int, error) { return 942001, nil }, sleep: func(time.Duration) {}, maxWait: 10 * time.Second}, layout.statusURL, layout.displayStatus)
	outputs["sync"] = struct {
		text  string
		lines []string
	}{buf.String(), []string{"STEP 4 of 4: Syncing Block Headers", "80 bytes each", "NOT the full blockchain", "Usually takes 1-3 minutes", "block 942001", "at the chain tip"}}
	buf.Reset()
	showFinal(deps, "standard", layout, "public-identity", "1FundingAddress", guidedSyncResult{synced: true, height: 942001})
	showFinal(deps, "gateway", layout, "public-identity", "", guidedSyncResult{})
	outputs["final"] = struct {
		text  string
		lines []string
	}{buf.String(), []string{"YOUR NODE IS LIVE", "sudo anvil wallet scan -config /etc/anvil/node-a.toml", "Run this any time you send more funds", "PAIR WITH ANOTHER GATEWAY", "sudo anvil gateway info -config /etc/anvil/node-a.toml", "sudo anvil gateway site add -config /etc/anvil/node-a.toml <domain-or-origin>", "sudo journalctl -u anvil-a -f", "sudo systemctl restart anvil-a", "RENAME YOUR NODE", "sudo anvil config set -config /etc/anvil/node-a.toml --base 'node.name=\"<new name>\"'", "sudo ufw allow 8333/tcp", "sudo ufw allow 9333/tcp", "http://8.8.8.7:9333/explorer", "sudo anvil token -config /etc/anvil/node-a.toml", "paste in Explorer", "Welcome to the Anvil mesh"}}
	for screen, output := range outputs {
		assertContainsAll(t, screen, output.text, output.lines)
	}
}

func assertContainsAll(t *testing.T, label, text string, wants []string) {
	t.Helper()
	for _, want := range wants {
		if !strings.Contains(text, want) {
			t.Errorf("%s missing %q\n--- output ---\n%s", label, want, text)
		}
	}
}
