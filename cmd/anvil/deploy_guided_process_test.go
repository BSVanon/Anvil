package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/config"
)

func runGuidedSubprocessMain() {
	var args []string
	if err := json.Unmarshal([]byte(os.Getenv("ANVIL_TEST_GUIDED_ARGS")), &args); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	if os.Getenv("ANVIL_TEST_GUIDED_HOST") == "1" {
		installGuidedTestHost(os.Getenv("ANVIL_TEST_GUIDED_ROOT"))
	}
	os.Args = append([]string{os.Args[0], "deploy", "--guided"}, args...)
	main()
}

func installGuidedTestHost(root string) {
	systemdDir := filepath.Join(root, "systemd")
	if err := os.MkdirAll(systemdDir, 0o755); err != nil {
		panic(err)
	}
	deployHost = deployHostOperations{
		assertRoot: func() {},
		ensureUser: func(string, bool) {},
		installBinary: func(src, dst string, _ []string) {
			if os.Getenv("ANVIL_TEST_GUIDED_FAIL_BINARY") == "1" {
				fatal("injected binary copy failure")
			}
			if err := atomicCopyFile(src, dst, 0o755); err != nil {
				fatal(err.Error())
			}
			appendGuidedTestLog(root, "binary", dst)
		},
		unitPath: func(service string) string { return filepath.Join(systemdDir, service+".service") },
		chownRecursive: func(path, _ string) error {
			if os.Getenv("ANVIL_TEST_GUIDED_LINKED") == "1" && filepath.Base(path) == "anvil" {
				left := []string{filepath.Join(path, "wallet", "planted")}
				reportLinkedFiles(left)
				noteLinkedFiles(left)
			}
			return nil
		},
		chown: func(string, string) error { return nil },
		run: func(name string, args ...string) error {
			appendGuidedTestLog(root, "commands", strings.Join(append([]string{name}, args...), " "))
			if os.Getenv("ANVIL_TEST_GUIDED_FAIL_SYSTEMD") == "1" && name == "systemctl" && len(args) > 0 && args[0] == "start" {
				fmt.Fprintln(os.Stdout, "injected systemd stdout")
				fmt.Fprintln(os.Stderr, "injected systemd stderr")
				return fmt.Errorf("injected systemd failure")
			}
			return nil
		},
	}
	deployAcquireUpgradeLock = func(string) (func(), bool, error) { return func() {}, true, nil }
	// The guided screens pause for 2 s after each step and between header
	// polls, 12 s or more in all, and the child's 20 s limit then fails a
	// loaded host. The pauses are pacing for a person reading, so the child
	// runs them at a thousandth of their length: the sequence of screens and
	// polls is unchanged, and no pause waits on anything.
	guidedSleep = func(d time.Duration) { time.Sleep(d / 1000) }
	deployAutoUpdateConfigureLocked = func(_ []deployPlan, enabled bool) error {
		appendGuidedTestLog(root, "auto-update", map[bool]string{true: "enabled", false: "disabled"}[enabled])
		return nil
	}
}

func appendGuidedTestLog(root, name, line string) {
	path := filepath.Join(root, name+".log")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		panic(err)
	}
	defer f.Close()
	_, _ = fmt.Fprintln(f, line)
}

func runGuidedProcess(t *testing.T, root string, environment map[string]string, args []string, setsid bool, stdin io.Reader) (string, error) {
	t.Helper()
	needsStatus := environment["ANVIL_UNATTENDED"] == "1" && (environment["ANVIL_MODE"] == "standard" || (environment["ANVIL_MODE"] == "gateway" && environment["ANVIL_API_HOST"] != "")) && environment["ANVIL_TEST_GUIDED_FAIL_BINARY"] != "1" && environment["ANVIL_TEST_GUIDED_NO_STATUS"] != "1"
	if needsStatus {
		status := newLoopbackTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"headers":{"height":942001}}`)
		}))
		defer status.Close()
		parsed, err := url.Parse(status.URL)
		if err != nil {
			t.Fatal(err)
		}
		if !hasAPIListenAssignment(args) {
			args = append(args, "--set", `node.api_listen="`+parsed.Host+`"`)
		}
		if err := os.WriteFile(filepath.Join(root, "status-address"), []byte(parsed.Host), 0o600); err != nil {
			t.Fatal(err)
		}
	} else if environment["ANVIL_TEST_GUIDED_FAIL_BINARY"] == "1" && !hasAPIListenAssignment(args) {
		args = append(args, "--set", `node.api_listen="127.0.0.1:1"`)
	}
	encoded, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^$")
	cmd.Stdin = stdin
	cmd.Env = environmentWithoutPrefix("ANVIL_")
	cmd.Env = append(cmd.Env, "ANVIL_TEST_GUIDED_PROCESS=1", "ANVIL_TEST_GUIDED_HOST=1", "ANVIL_TEST_GUIDED_ARGS="+string(encoded), "ANVIL_TEST_GUIDED_ROOT="+root)
	for key, value := range environment {
		cmd.Env = append(cmd.Env, key+"="+value)
	}
	if setsid {
		cmd.SysProcAttr = guidedProcessGroup()
	}
	out, runErr := cmd.CombinedOutput()
	if ctx.Err() == context.DeadlineExceeded {
		t.Fatalf("guided subprocess exceeded 20 seconds; output:\n%s", out)
	}
	return string(out), runErr
}

func hasAPIListenAssignment(args []string) bool {
	for _, arg := range args {
		if strings.HasPrefix(arg, "node.api_listen=") {
			return true
		}
	}
	return false
}

func environmentWithoutPrefix(prefix string) []string {
	environment := make([]string, 0, len(os.Environ()))
	for _, entry := range os.Environ() {
		if !strings.HasPrefix(entry, prefix) {
			environment = append(environment, entry)
		}
	}
	return environment
}

func guidedTempArgs(root string, extra ...string) []string {
	args := []string{"--config-dir", filepath.Join(root, "etc"), "--data-dir", filepath.Join(root, "var"), "--install-dir", filepath.Join(root, "opt"), "--name", "test-node", "--public-url", "http://8.8.8.8:9333"}
	return append(args, extra...)
}

func writeGuidedSentinel(t *testing.T, root string) {
	t.Helper()
	configDir := filepath.Join(root, "etc")
	if err := os.MkdirAll(configDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configDir, "node-a.env"), []byte("ANVIL_IDENTITY_WIF="+guidedTestWIF+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestGuidedSubprocessUnattendedGatewayDeploys(t *testing.T) {
	root := t.TempDir()
	writeGuidedSentinel(t, root)
	out, err := runGuidedProcess(t, root, map[string]string{"ANVIL_UNATTENDED": "1", "ANVIL_MODE": "gateway", "ANVIL_API_HOST": "gateway.example.invalid"}, guidedTempArgs(root), true, nil)
	if err != nil {
		t.Fatalf("gateway guided deploy: %v\n%s", err, out)
	}
	assertContainsAll(t, "gateway output", out, []string{"YOUR NODE IS LIVE", "no funding needed", "must be open to the internet"})
	if strings.Contains(out, "STEP 3 of 4: Fund Your Node") || strings.Contains(out, guidedTestWIF) || strings.Contains(out, "are not used yet") {
		t.Fatalf("gateway restored-scenario assertion failed:\n%s", out)
	}
	for _, path := range []string{filepath.Join(root, "etc", "node-a.toml"), filepath.Join(root, "opt", "anvil"), filepath.Join(root, "systemd", "anvil-a.service")} {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("production deploy did not create %s: %v", path, err)
		}
	}
	if strings.Contains(out, "=== Anvil Deploy ===") {
		t.Fatalf("successful deploy internals were not quiet:\n%s", out)
	}
}

// The guided install drops deploy's captured output on success, so the files
// the ownership walk left alone must still reach the operator.
func TestGuidedInstallShowsLinkedFileWarningsOnSuccess(t *testing.T) {
	root := t.TempDir()
	writeGuidedSentinel(t, root)
	out, err := runGuidedProcess(t, root, map[string]string{"ANVIL_UNATTENDED": "1", "ANVIL_MODE": "standard", "ANVIL_TEST_GUIDED_LINKED": "1"}, guidedTempArgs(root), true, nil)
	if err != nil {
		t.Fatalf("guided deploy: %v\n%s", err, out)
	}
	assertContainsAll(t, "guided output", out, []string{"YOUR NODE IS LIVE", filepath.Join("anvil", "wallet", "planted") + " has several hard links"})
	if n := strings.Count(out, "has several hard links"); n != 1 {
		t.Fatalf("the warning appeared %d times:\n%s", n, out)
	}
}

func TestGuidedSubprocessUnattendedStandardDeploys(t *testing.T) {
	root := t.TempDir()
	writeGuidedSentinel(t, root)
	out, err := runGuidedProcess(t, root, map[string]string{"ANVIL_UNATTENDED": "1", "ANVIL_MODE": "standard", "ANVIL_API_HOST": "ignored.invalid", "ANVIL_GATEWAY_PEERS": "malformed"}, guidedTempArgs(root), true, nil)
	if err != nil {
		t.Fatalf("standard guided deploy: %v\n%s", err, out)
	}
	assertContainsAll(t, "standard output", out, []string{"STEP 3 of 4: Fund Your Node", "YOUR NODE IS LIVE"})
	if strings.Contains(out, guidedTestWIF) {
		t.Fatal("standard guided output contained the WIF sentinel")
	}
	written, err := os.ReadFile(filepath.Join(root, "etc", "node-a.toml"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(written), config.DefaultMeshSeed) {
		t.Fatal("standard guided deployment did not render DefaultMeshSeed")
	}
}

func TestGuidedAutoUpdateEnvironmentEnablesAfterHealthyDeploy(t *testing.T) {
	root := t.TempDir()
	out, err := runGuidedProcess(t, root, map[string]string{"ANVIL_UNATTENDED": "1", "ANVIL_MODE": "standard", "ANVIL_AUTO_UPDATE": "1"}, guidedTempArgs(root), true, nil)
	if err != nil {
		t.Fatalf("guided automatic update deploy: %v\n%s", err, out)
	}
	marker, err := os.ReadFile(filepath.Join(root, "auto-update.log"))
	if err != nil || string(marker) != "enabled\n" {
		t.Fatalf("automatic update marker=%q error=%v", marker, err)
	}
}

func TestGuidedAutoUpdateStaysOffWhenResolvedHealthFails(t *testing.T) {
	root := t.TempDir()
	env := map[string]string{"ANVIL_TEST_GUIDED_NO_STATUS": "1", "ANVIL_UNATTENDED": "1", "ANVIL_MODE": "standard", "ANVIL_AUTO_UPDATE": "1"}
	args := guidedTempArgs(root, "--set", `node.api_listen="127.0.0.1:1"`)
	out, err := runGuidedProcess(t, root, env, args, true, nil)
	if err == nil || !strings.Contains(out, "automatic updates were left off because 1 node(s) were unhealthy") {
		t.Fatalf("unhealthy guided deploy did not fail closed: %v\n%s", err, out)
	}
	marker, markerErr := os.ReadFile(filepath.Join(root, "auto-update.log"))
	if markerErr != nil || string(marker) != "disabled\n" {
		t.Fatalf("automatic updates were not recorded disabled after failed health: marker=%q err=%v", marker, markerErr)
	}
}

func TestGuidedSystemdFailureReplaysOutputAndFails(t *testing.T) {
	root := t.TempDir()
	env := map[string]string{"ANVIL_TEST_GUIDED_FAIL_SYSTEMD": "1", "ANVIL_TEST_GUIDED_NO_STATUS": "1", "ANVIL_UNATTENDED": "1", "ANVIL_MODE": "standard"}
	out, err := runGuidedProcess(t, root, env, guidedTempArgs(root, "--skip-health"), true, nil)
	if err == nil {
		t.Fatalf("systemd failure exited zero:\n%s", out)
	}
	assertContainsAll(t, "systemd failure output", out, []string{"injected systemd stdout", "injected systemd stderr", "injected systemd failure", "required systemd step"})
	if strings.Contains(out, "✓ Systemd service created and started") || strings.Contains(out, "YOUR NODE IS LIVE") {
		t.Fatalf("systemd failure printed completion output:\n%s", out)
	}
}

func TestGuidedHealthFailureWithoutAutoUpdateReplaysOutputAndFails(t *testing.T) {
	root := t.TempDir()
	env := map[string]string{"ANVIL_TEST_GUIDED_NO_STATUS": "1", "ANVIL_UNATTENDED": "1", "ANVIL_MODE": "standard"}
	args := guidedTempArgs(root, "--set", `node.api_listen="127.0.0.1:1"`)
	out, err := runGuidedProcess(t, root, env, args, true, nil)
	if err == nil {
		t.Fatalf("health failure exited zero:\n%s", out)
	}
	assertContainsAll(t, "health failure output", out, []string{"Some nodes did not pass health check", "1 node failed its health check"})
	if strings.Contains(out, "✓ Systemd service created and started") || strings.Contains(out, "YOUR NODE IS LIVE") {
		t.Fatalf("health failure printed completion output:\n%s", out)
	}
}

func TestGuidedSubprocessRequiredEnvironmentExitsNonZero(t *testing.T) {
	for _, test := range []struct {
		name string
		env  map[string]string
		want string
	}{{"mode", map[string]string{"ANVIL_UNATTENDED": "1"}, "ANVIL_MODE"}, {"api host", map[string]string{"ANVIL_UNATTENDED": "1", "ANVIL_MODE": "gateway"}, "ANVIL_API_HOST"}} {
		t.Run(test.name, func(t *testing.T) {
			out, err := runGuidedProcess(t, t.TempDir(), test.env, nil, true, nil)
			if err == nil || !strings.Contains(out, test.want) {
				t.Fatalf("error=%v, want non-zero naming %s; output:\n%s", err, test.want, out)
			}
		})
	}
}

func TestGuidedSubprocessNoTTYIsBoundedAndClear(t *testing.T) {
	devNull, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer devNull.Close()
	out, runErr := runGuidedProcess(t, t.TempDir(), nil, nil, true, devNull)
	if runErr == nil || !strings.Contains(out, "ANVIL_UNATTENDED=1") || !strings.Contains(out, "Install section of README.md") {
		t.Fatalf("error=%v, expected no-TTY guidance with README pointer; output:\n%s", runErr, out)
	}
}
