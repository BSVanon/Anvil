// Package scripts tests the small bootstrap installer without network, root, or
// system services. Guided-screen behavior is tested with injected Go I/O in
// cmd/anvil/deploy_guided_test.go.
package scripts

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const installerWIF = "WIF_TEST_SENTINEL_DO_NOT_PRINT_5KQneverrealjustatestfixture"

type harness struct {
	t                         *testing.T
	root, bin, script, binary string
}

func newHarness(t *testing.T, binary string) *harness {
	t.Helper()
	root := t.TempDir()
	bin := filepath.Join(root, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(bin, "curl")
	write(t, path, `#!/bin/bash
set -eu
url=""; out=""
while [ "$#" -gt 0 ]; do
  case "$1" in
    -o) out="$2"; shift 2 ;;
    -w) shift 2 ;;
    http*) url="$1"; shift ;;
    *) shift ;;
  esac
done
[ -z "${ANVIL_TEST_CURL_LOG:-}" ] || printf '%s\n' "$url" >> "$ANVIL_TEST_CURL_LOG"
case "$url" in
  */releases/latest) printf '%s' 'https://github.com/BSVanon/Anvil/releases/tag/v3.8.0' ;;
  *checksums.txt) sha256sum "$ANVIL_TEST_BINARY" | sed 's|  .*|  anvil-linux-amd64|' > "$out" ;;
  *anvil-linux-amd64) cp "$ANVIL_TEST_BINARY" "$out" ;;
  *) exit 1 ;;
esac
`)
	script, err := filepath.Abs("install.sh")
	if err != nil {
		t.Fatal(err)
	}
	return &harness{t: t, root: root, bin: bin, script: script, binary: binary}
}

func write(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
}

func (h *harness) run(args ...string) (string, error) {
	h.t.Helper()
	tmpDir := filepath.Join(h.root, "tmp")
	if err := os.MkdirAll(tmpDir, 0o755); err != nil {
		h.t.Fatal(err)
	}
	cmd := exec.Command("bash", append([]string{h.script}, args...)...)
	cmd.Env = append(os.Environ(), "PATH="+h.bin+":"+os.Getenv("PATH"), "TMPDIR="+tmpDir, "ANVIL_INSTALL_TEST_ROOT="+h.root, "ANVIL_INSTALL_DIR="+filepath.Join(h.root, "opt"), "ANVIL_TEST_BINARY="+h.binary)
	b, err := cmd.CombinedOutput()
	return string(b), err
}

func TestFreshInstallExecsGuidedAndPassesSettings(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "anvil")
	write(t, bin, "#!/bin/bash\nmkdir -p \"$ANVIL_INSTALL_TEST_ROOT/etc/anvil\"\nprintf 'ANVIL_IDENTITY_WIF="+installerWIF+"\\n' > \"$ANVIL_INSTALL_TEST_ROOT/etc/anvil/node-a.env\"\nprintf '%s\\n' \"$*\"\n")
	h := newHarness(t, bin)
	out, err := h.run("--set", "content.serve=scoped", "--set", "capbox.toll_quote_ttl_seconds=120", "--auto-update")
	if err != nil {
		t.Fatalf("fresh install: %v: %s", err, out)
	}
	for _, want := range []string{
		"deploy --guided --set content.serve=scoped --set capbox.toll_quote_ttl_seconds=120 --auto-update",
		"SHA256 verified",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q: %s", want, out)
		}
	}
	if strings.Contains(out, installerWIF) {
		t.Fatal("installer printed WIF sentinel")
	}
}

func TestExistingInstallCallsInstalledUpgrade(t *testing.T) {
	h := newHarness(t, filepath.Join(t.TempDir(), "unused"))
	installed := filepath.Join(h.root, "opt", "anvil")
	if err := os.MkdirAll(filepath.Dir(installed), 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, installed, "#!/bin/bash\nprintf 'installed:%s\\n' \"$*\"\n")
	config := filepath.Join(h.root, "etc", "anvil", "node-a.toml")
	if err := os.MkdirAll(filepath.Dir(config), 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, config, "# installed\n")
	out, err := h.run()
	if err != nil || !strings.Contains(out, "installed:upgrade") {
		t.Fatalf("existing install did not run installed upgrade: %v: %s", err, out)
	}
}

func TestExistingInstallWithoutSHA256SumCallsInstalledUpgrade(t *testing.T) {
	h := newHarness(t, filepath.Join(t.TempDir(), "unused"))
	installed := filepath.Join(h.root, "opt", "anvil")
	if err := os.MkdirAll(filepath.Dir(installed), 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, installed, "#!/bin/bash\nprintf 'installed:%s\\n' \"$*\"\n")
	config := filepath.Join(h.root, "etc", "anvil", "node-a.toml")
	if err := os.MkdirAll(filepath.Dir(config), 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, config, "# installed\n")

	cmd := exec.Command("bash", h.script)
	cmd.Env = []string{"PATH=" + h.bin, "ANVIL_INSTALL_TEST_ROOT=" + h.root, "ANVIL_INSTALL_DIR=" + filepath.Join(h.root, "opt")}
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "installed:upgrade") {
		t.Fatalf("existing install required fresh-install tools: %v: %s", err, out)
	}
}

func TestExistingConfigWithoutBinaryFailsWithRecovery(t *testing.T) {
	h := newHarness(t, filepath.Join(t.TempDir(), "unused"))
	config := filepath.Join(h.root, "etc", "anvil", "node-a.toml")
	if err := os.MkdirAll(filepath.Dir(config), 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, config, "# installed\n")
	out, err := h.run()
	if err == nil || !strings.Contains(out, "Restore the installed binary") || !strings.Contains(out, config) {
		t.Fatalf("config without binary did not fail safely: %v: %s", err, out)
	}
}

func TestBinaryWithoutConfigTakesFreshInstallPath(t *testing.T) {
	fresh := filepath.Join(t.TempDir(), "fresh")
	write(t, fresh, "#!/bin/bash\necho fresh:$*\n")
	h := newHarness(t, fresh)
	installed := filepath.Join(h.root, "opt", "anvil")
	if err := os.MkdirAll(filepath.Dir(installed), 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, installed, "#!/bin/bash\necho installed:$*\n")
	out, err := h.run()
	if err != nil || !strings.Contains(out, "fresh:deploy --guided") || strings.Contains(out, "installed:upgrade") {
		t.Fatalf("binary without config was not a fresh install: %v: %s", err, out)
	}
}

func TestSHAMismatchAborts(t *testing.T) {
	t.Setenv("ANVIL_VERSION", "v3.8.0")
	bin := filepath.Join(t.TempDir(), "anvil")
	write(t, bin, "#!/bin/bash\nexit 0\n")
	h := newHarness(t, bin)
	write(t, filepath.Join(h.bin, "curl"), `#!/bin/bash
out="$4"
case "$2" in *checksums.txt) echo '0000  anvil-linux-amd64' > "$out";; *) cp "$ANVIL_TEST_BINARY" "$out";; esac
`)
	out, err := h.run()
	if err == nil || !strings.Contains(out, "SHA-256 mismatch") {
		t.Fatalf("mismatch did not abort: %v: %s", err, out)
	}
}

func TestChecksumRequiresExactAssetFilename(t *testing.T) {
	t.Setenv("ANVIL_VERSION", "v3.8.0")
	bin := filepath.Join(t.TempDir(), "anvil")
	write(t, bin, "#!/bin/bash\necho deploy-must-not-run\n")
	h := newHarness(t, bin)
	write(t, filepath.Join(h.bin, "curl"), `#!/bin/bash
out=""
while [ "$#" -gt 0 ]; do
  case "$1" in -o) out="$2"; shift 2;; *) url="$1"; shift;; esac
done
case "$url" in
  *checksums.txt) sha256sum "$ANVIL_TEST_BINARY" | sed 's|  .*|  anvil-linux-amd64.backup|' > "$out" ;;
  *) cp "$ANVIL_TEST_BINARY" "$out" ;;
esac
`)
	out, err := h.run()
	if err == nil || !strings.Contains(out, "no checksum for anvil-linux-amd64") || strings.Contains(out, "deploy-must-not-run") {
		t.Fatalf("near-match checksum filename was accepted: %v: %s", err, out)
	}
}

func TestDeployFailureIsVisible(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "anvil")
	write(t, bin, "#!/bin/bash\necho 'deploy exploded' >&2\nexit 42\n")
	out, err := newHarness(t, bin).run()
	exitErr, ok := err.(*exec.ExitError)
	if err == nil || !ok || exitErr.ExitCode() != 42 || !strings.Contains(out, "deploy exploded") {
		t.Fatalf("deploy error was hidden: %v: %s", err, out)
	}
}

func TestFreshInstallCleansBothTemporaryDownloads(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "anvil")
	write(t, bin, "#!/bin/bash\nexit 0\n")
	h := newHarness(t, bin)
	if out, err := h.run(); err != nil {
		t.Fatalf("fresh install: %v: %s", err, out)
	}
	entries, err := os.ReadDir(filepath.Join(h.root, "tmp"))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("temporary downloads were not cleaned: %v", entries)
	}
}

func TestLatestResolvesOnceAndPinsBothAssets(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "anvil")
	write(t, bin, "#!/bin/bash\nexit 0\n")
	h := newHarness(t, bin)
	logPath := filepath.Join(t.TempDir(), "curl.log")
	t.Setenv("ANVIL_TEST_CURL_LOG", logPath)
	if out, err := h.run(); err != nil {
		t.Fatalf("latest install: %v: %s", err, out)
	}
	b, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	log := string(b)
	if strings.Count(log, "/releases/latest") != 1 {
		t.Fatalf("latest resolved %d times:\n%s", strings.Count(log, "/releases/latest"), log)
	}
	for _, asset := range []string{"/releases/download/v3.8.0/anvil-linux-amd64", "/releases/download/v3.8.0/checksums.txt"} {
		if !strings.Contains(log, asset) {
			t.Errorf("asset was not pinned to resolved tag: %s\n%s", asset, log)
		}
	}
}

func TestLatestResolutionFailureAbortsBeforeDownload(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "anvil")
	write(t, bin, "#!/bin/bash\nexit 0\n")
	h := newHarness(t, bin)
	write(t, filepath.Join(h.bin, "curl"), "#!/bin/bash\nexit 7\n")
	out, err := h.run()
	if err == nil || !strings.Contains(out, "could not resolve the latest") {
		t.Fatalf("unresolved latest did not abort: %v: %s", err, out)
	}
}

func TestInstallerStaysSmall(t *testing.T) {
	b, err := os.ReadFile("install.sh")
	if err != nil {
		t.Fatal(err)
	}
	if lines := strings.Count(string(b), "\n"); lines > 150 {
		t.Fatalf("install.sh has %d lines; cap is 150", lines)
	}
}

func TestInstallDirectoryOverrideIsTestRootOnly(t *testing.T) {
	b, err := os.ReadFile("install.sh")
	if err != nil {
		t.Fatal(err)
	}
	source := string(b)
	fixed := strings.Index(source, "INSTALL_DIR=/opt/anvil")
	testBranch := strings.Index(source, `if [ -n "${ANVIL_INSTALL_TEST_ROOT:-}" ]`)
	override := strings.Index(source, `INSTALL_DIR="${ANVIL_INSTALL_DIR:-$ANVIL_INSTALL_TEST_ROOT/opt/anvil}"`)
	if fixed < 0 || testBranch < 0 || override < 0 {
		t.Fatal("install directory assignments are missing")
	}
	branchEnd := strings.Index(source[testBranch:], "\nfi") + testBranch
	if testBranch < fixed || override < testBranch || branchEnd < override {
		t.Fatal("production install directory is not fixed outside the explicit test-root branch")
	}
}

func TestFreshInstallModesUnderUmask(t *testing.T) {
	for _, mask := range []string{"077", "777"} {
		t.Run(mask, func(t *testing.T) {
			bin := filepath.Join(t.TempDir(), "anvil")
			write(t, bin, `#!/bin/bash
set -eu
[ "$(stat -c %a "$0")" = 755 ]
checksums=("$TMPDIR"/anvil-checksums.*)
[ "$(stat -c %a "${checksums[0]}")" = 600 ]
`)
			h := newHarness(t, bin)
			wrapper := filepath.Join(h.root, "run-install")
			t.Setenv("ANVIL_TEST_INSTALL_SCRIPT", h.script)
			t.Setenv("ANVIL_TEST_UMASK", mask)
			write(t, wrapper, "#!/bin/bash\numask \"$ANVIL_TEST_UMASK\"\nexec bash \"$ANVIL_TEST_INSTALL_SCRIPT\" \"$@\"\n")
			h.script = wrapper
			if out, err := h.run(); err != nil {
				t.Fatalf("install with umask %s: %v: %s", mask, err, out)
			}
		})
	}
}
