// Package scripts tests the installer at scripts/install.sh.
//
// It never runs the real script against the real system: every
// externally-affecting command the fresh-install path can reach (the
// anvil binary, curl, apt-get) is replaced with a stub on PATH, and
// ANVIL_INSTALL_TEST_ROOT redirects the install/config paths (normally
// /opt/anvil and /etc/anvil, both root-owned) into a per-test temp
// directory. That same variable also skips install.sh's root check, so
// these tests run as the current user. No test ever invokes a real
// network call, a real systemd unit, or a real root action.
package scripts

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"
)

// wifSentinel stands in for a real identity WIF. The fake "anvil deploy"
// below writes it to the identity .env file, exactly where the real
// deploy would write a real WIF. Every test that completes a run asserts
// this string never appears in the captured output — proving install.sh
// has no path that prints, logs, or otherwise echoes the identity file.
const wifSentinel = "WIF_TEST_SENTINEL_DO_NOT_PRINT_5KQneverrealjustatestfixture"

// fakeAnvilScript stands in for the real anvil binary. install.sh only
// ever calls three subcommands on the fresh-install path: deploy, info,
// and (on the upgrade path, not exercised here) --version.
const fakeAnvilScript = `#!/bin/bash
set -e
case "$1" in
  deploy)
    root="${ANVIL_INSTALL_TEST_ROOT:?ANVIL_INSTALL_TEST_ROOT must be set}"
    conf="$root/etc-anvil/node-a.toml"
    mkdir -p "$(dirname "$conf")"
    echo "# stub config, not a real node" > "$conf"
    echo "ANVIL_IDENTITY_WIF=` + wifSentinel + `" > "${conf%.toml}.env"
    exit 0
    ;;
  info)
    echo '{"identity_key":"02aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","address":"1FakeTestAddrXXXXXXXXXXXXXXXXXXXX"}'
    exit 0
    ;;
  --version)
    echo "anvil version test-stub"
    exit 0
    ;;
  *)
    exit 0
    ;;
esac
`

// fakeCurlScript intercepts the fresh-install path's two real network
// calls (the header-sync status poll and the explorer IP lookup) so
// tests never touch the network. Anything else (unused here, since the
// binary/checksum download is bypassed via ANVIL_LOCAL_BINARY) fails
// closed rather than silently reaching the real curl.
const fakeCurlScript = `#!/bin/bash
for arg in "$@"; do
  case "$arg" in
    *ifconfig.me*) echo "203.0.113.1"; exit 0 ;;
    *127.0.0.1*) exit 1 ;;
  esac
done
exit 1
`

// fakeAptGetScript stands in for apt-get so a missing qrencode never
// triggers a real (if harmless) package-manager invocation during tests.
const fakeAptGetScript = `#!/bin/bash
exit 0
`

// fakeSystemctlScript stands in for systemctl. install.sh's own "|| true"
// already tolerates any failure here (no unit installed yet, on a fresh
// box with no systemd bus reachable at all), so this only needs to fail
// fast: on a box with no D-Bus session, the real systemctl instead blocks
// for a ~25s connection timeout per call — harmless but slow, and this
// keeps the suite's runtime independent of that environment quirk.
const fakeSystemctlScript = `#!/bin/bash
exit 1
`

// harness bundles the stub PATH and environment an install.sh run under
// test needs.
type harness struct {
	t          *testing.T
	root       string
	binDir     string
	scriptPath string
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("install.sh is a Linux/bash installer; not applicable on windows")
	}

	tmp := t.TempDir()
	binDir := filepath.Join(tmp, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatalf("mkdir stub bin dir: %v", err)
	}
	writeStub(t, filepath.Join(binDir, "anvil"), fakeAnvilScript)
	writeStub(t, filepath.Join(binDir, "curl"), fakeCurlScript)
	writeStub(t, filepath.Join(binDir, "apt-get"), fakeAptGetScript)
	writeStub(t, filepath.Join(binDir, "systemctl"), fakeSystemctlScript)

	scriptPath, err := filepath.Abs("install.sh")
	if err != nil {
		t.Fatalf("resolve install.sh path: %v", err)
	}

	return &harness{
		t:          t,
		root:       filepath.Join(tmp, "root"),
		binDir:     binDir,
		scriptPath: scriptPath,
	}
}

func writeStub(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
		t.Fatalf("write stub %s: %v", path, err)
	}
}

// run executes install.sh with extraEnv layered on top of the stub rig's
// defaults, detached from any controlling terminal and with stdin from
// /dev/null — the no-tty condition the spec asks tests to simulate via
// setsid or a /dev/null stdin redirect. It returns combined stdout and
// stderr, and the run's error (nil on exit 0).
func (h *harness) run(extraEnv map[string]string) (string, error) {
	h.t.Helper()

	env := map[string]string{
		"PATH":                    h.binDir + ":" + os.Getenv("PATH"),
		"HOME":                    os.Getenv("HOME"),
		"ANVIL_INSTALL_TEST_ROOT": h.root,
		"ANVIL_LOCAL_BINARY":      filepath.Join(h.binDir, "anvil"),
		"ANVIL_INSTALL_MAX_WAIT":  "0",
	}
	for k, v := range extraEnv {
		env[k] = v
	}
	envList := make([]string, 0, len(env))
	for k, v := range env {
		envList = append(envList, k+"="+v)
	}

	cmd := exec.Command("bash", h.scriptPath)
	cmd.Env = envList

	devNull, err := os.Open(os.DevNull)
	if err != nil {
		h.t.Fatalf("open %s: %v", os.DevNull, err)
	}
	defer devNull.Close()
	cmd.Stdin = devNull

	// Detach from any controlling terminal (equivalent to running the
	// real script under `setsid`), so /dev/tty cannot be opened and the
	// process is its own session/process-group leader for the timeout
	// kill below.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}

	var out strings.Builder
	cmd.Stdout = &out
	cmd.Stderr = &out

	if err := cmd.Start(); err != nil {
		h.t.Fatalf("start install.sh: %v", err)
	}

	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()

	select {
	case waitErr := <-done:
		return out.String(), waitErr
	case <-time.After(60 * time.Second):
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		h.t.Fatalf("install.sh timed out after 60s; output so far:\n%s", out.String())
		return out.String(), nil
	}
}

// Proves: unattended mode with every variable set runs past the screens
// with no tty — and, in the same gateway run, that gateway mode skips
// the funding screen, replaces it with the one-line notice, never
// prints the identity WIF, and carries the corrected ports-80-443 copy.
func TestUnattendedGatewayRunsPastScreensNoTTY(t *testing.T) {
	h := newHarness(t)
	out, err := h.run(map[string]string{
		"ANVIL_UNATTENDED": "1",
		"ANVIL_MODE":       "gateway",
		"ANVIL_API_HOST":   "gateway.test.invalid",
	})
	if err != nil {
		t.Fatalf("expected a clean exit, got %v\n--- output ---\n%s", err, out)
	}
	if !strings.Contains(out, "YOUR NODE IS LIVE") {
		t.Errorf("run did not reach the final screen\n--- output ---\n%s", out)
	}
	if strings.Contains(out, "STEP 3 of 4: Fund Your Node") {
		t.Errorf("gateway mode must skip the funding screen\n--- output ---\n%s", out)
	}
	if !strings.Contains(out, "no funding needed") {
		t.Errorf("expected the gateway one-line funding notice\n--- output ---\n%s", out)
	}
	if strings.Contains(out, wifSentinel) {
		t.Errorf("the identity WIF must never be printed\n--- output ---\n%s", out)
	}
	if strings.Contains(out, "are not used yet") {
		t.Errorf("stale ports-80/443 copy is still present\n--- output ---\n%s", out)
	}
	if !strings.Contains(out, "must be open to the internet") {
		t.Errorf("expected the corrected ports-80/443 copy\n--- output ---\n%s", out)
	}
}

// Contrast case for the above: standard mode must keep showing the
// funding screen (item 1 only changes gateway mode), and must likewise
// never print the identity WIF.
func TestUnattendedStandardShowsFundingScreen(t *testing.T) {
	h := newHarness(t)
	out, err := h.run(map[string]string{
		"ANVIL_UNATTENDED": "1",
		"ANVIL_MODE":       "standard",
	})
	if err != nil {
		t.Fatalf("expected a clean exit, got %v\n--- output ---\n%s", err, out)
	}
	if !strings.Contains(out, "STEP 3 of 4: Fund Your Node") {
		t.Errorf("standard mode must still show the funding screen\n--- output ---\n%s", out)
	}
	if strings.Contains(out, wifSentinel) {
		t.Errorf("the identity WIF must never be printed\n--- output ---\n%s", out)
	}
}

// Proves: a missing required variable exits non-zero, naming it —
// ANVIL_MODE is required as soon as ANVIL_UNATTENDED=1.
func TestUnattendedMissingModeExitsNonZero(t *testing.T) {
	h := newHarness(t)
	out, err := h.run(map[string]string{
		"ANVIL_UNATTENDED": "1",
	})
	if err == nil {
		t.Fatalf("expected a non-zero exit\n--- output ---\n%s", out)
	}
	if !strings.Contains(out, "ANVIL_MODE") {
		t.Errorf("expected the error to name ANVIL_MODE\n--- output ---\n%s", out)
	}
}

// Same proof, for the gateway-only required variable.
func TestUnattendedMissingAPIHostExitsNonZero(t *testing.T) {
	h := newHarness(t)
	out, err := h.run(map[string]string{
		"ANVIL_UNATTENDED": "1",
		"ANVIL_MODE":       "gateway",
	})
	if err == nil {
		t.Fatalf("expected a non-zero exit\n--- output ---\n%s", out)
	}
	if !strings.Contains(out, "ANVIL_API_HOST") {
		t.Errorf("expected the error to name ANVIL_API_HOST\n--- output ---\n%s", out)
	}
}

// Proves: with no controlling terminal and ANVIL_UNATTENDED not set, the
// script exits non-zero with a message pointing at the fix, instead of
// hanging on a /dev/tty read or dying with a raw `set -e` failure.
func TestNoTTYWithoutUnattendedGivesClearMessage(t *testing.T) {
	h := newHarness(t)
	out, err := h.run(map[string]string{})
	if err == nil {
		t.Fatalf("expected a non-zero exit\n--- output ---\n%s", out)
	}
	if !strings.Contains(out, "ANVIL_UNATTENDED=1") {
		t.Errorf("expected the error to point at ANVIL_UNATTENDED=1\n--- output ---\n%s", out)
	}
}
