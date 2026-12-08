//go:build unix

package main

import (
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"testing"
)

const secretTOML = "[node]\nname = \"n\"\n\n[identity]\nwif = \"not-a-real-key\"\n"
const plainTOML = "[node]\nname = \"n\"\n\n[identity]\nwif = \"\"\n\n[api]\nauth_token = \"\"\n"

// stubDaemonAccount makes the doctor see an "anvil" account whose group is
// gid, and a root caller when asRoot is set, without chowning anything.
func stubDaemonAccount(t *testing.T, gid int, asRoot bool) {
	t.Helper()
	originalLookup, originalGroup, originalUID, originalChown := lookupDoctorDaemonUser, lookupDoctorDaemonGroup, effectiveUID, configSecretChown
	t.Cleanup(func() {
		lookupDoctorDaemonUser, lookupDoctorDaemonGroup, effectiveUID, configSecretChown = originalLookup, originalGroup, originalUID, originalChown
	})
	lookupDoctorDaemonGroup = func(string) (*user.Group, error) {
		return &user.Group{Name: "anvil", Gid: strconv.Itoa(gid)}, nil
	}
	lookupDoctorDaemonUser = func(string) (*user.User, error) {
		return &user.User{Username: "anvil", Uid: "999", Gid: strconv.Itoa(gid)}, nil
	}
	effectiveUID = func() int {
		if asRoot {
			return 0
		}
		return 1000
	}
	configSecretChown = func(file *os.File, gid int) error { return file.Chown(-1, gid) }
}

func writeNodeTOML(t *testing.T, content string, mode os.FileMode) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "node-a.toml")
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
	return path
}

func modeOf(t *testing.T, path string) os.FileMode {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info.Mode().Perm()
}

func TestTOMLSetsSecret(t *testing.T) {
	cases := map[string]bool{
		secretTOML:                      true,
		plainTOML:                       false,
		"[api]\nauth_token = \"t\"\n":   true,
		"[api]\nauth_token = \"  \"\n":  false,
		"[node]\nname = \"identity\"\n": false,
		"this is not toml [[[":          false,
		"[identity]\nwif = 5\n":         false,
		"[other]\nwif = \"x\"\n":        false,
		"":                              false,
	}
	for text, want := range cases {
		if got := tomlSetsSecret([]byte(text)); got != want {
			t.Errorf("tomlSetsSecret(%q) = %v, want %v", text, got, want)
		}
	}
}

func TestDoctorReportsReadableSecretConfigAndFixesIt(t *testing.T) {
	gid := os.Getgid()
	stubDaemonAccount(t, gid, true)
	path := writeNodeTOML(t, secretTOML, 0o644)

	if got := doctorConfigFilePrivacy(path, false, true); got != 1 {
		t.Fatalf("diagnose-only issues = %d, want 1", got)
	}
	if mode := modeOf(t, path); mode != 0o644 {
		t.Fatalf("diagnose-only changed the mode to %04o", mode)
	}
	if got := doctorConfigFilePrivacy(path, true, true); got != 0 {
		t.Fatalf("fix issues = %d, want 0", got)
	}
	if mode := modeOf(t, path); mode != 0o640 {
		t.Fatalf("mode after fix = %04o, want 0640", mode)
	}
	if got := doctorConfigFilePrivacy(path, true, true); got != 0 {
		t.Fatalf("second run issues = %d, want 0", got)
	}
}

func TestDoctorLeavesConfigWithoutSecretAlone(t *testing.T) {
	stubDaemonAccount(t, os.Getgid(), true)
	path := writeNodeTOML(t, plainTOML, 0o644)
	if got := doctorConfigFilePrivacy(path, true, true); got != 0 {
		t.Fatalf("issues = %d, want 0", got)
	}
	if mode := modeOf(t, path); mode != 0o644 {
		t.Fatalf("a TOML with no secret was changed to %04o", mode)
	}
}

func TestDoctorConfigFixNeedsRoot(t *testing.T) {
	stubDaemonAccount(t, os.Getgid(), false)
	path := writeNodeTOML(t, secretTOML, 0o644)
	if got := doctorConfigFilePrivacy(path, true, true); got != 1 {
		t.Fatalf("issues = %d, want 1", got)
	}
	if mode := modeOf(t, path); mode != 0o644 {
		t.Fatalf("a non-root run changed the mode to %04o", mode)
	}
}

func TestDoctorTreatsGroupReadByAnotherGroupAsExposed(t *testing.T) {
	// The file's group is this process's group; the "anvil" group is another.
	stubDaemonAccount(t, os.Getgid()+1, true)
	path := writeNodeTOML(t, secretTOML, 0o640)
	if got := doctorConfigFilePrivacy(path, false, true); got != 1 {
		t.Fatalf("issues = %d, want 1", got)
	}
}

func TestDoctorConfigPrivateModesAreNotReported(t *testing.T) {
	stubDaemonAccount(t, os.Getgid(), true)
	for _, mode := range []os.FileMode{0o600, 0o640} {
		path := writeNodeTOML(t, secretTOML, mode)
		if got := doctorConfigFilePrivacy(path, true, true); got != 0 {
			t.Errorf("mode %04o: issues = %d, want 0", mode, got)
		}
		if got := modeOf(t, path); got != mode {
			t.Errorf("mode %04o became %04o", mode, got)
		}
	}
}

func TestDoctorCoversEveryNodeConfigInTheDirectory(t *testing.T) {
	stubDaemonAccount(t, os.Getgid(), true)
	dir := t.TempDir()
	for name, content := range map[string]string{"node-a.toml": plainTOML, "node-b.toml": secretTOML, "other.toml": secretTOML} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if got := doctorConfigFilePrivacy(filepath.Join(dir, "node-a.toml"), true, true); got != 0 {
		t.Fatalf("issues = %d, want 0 after the fix", got)
	}
	if mode := modeOf(t, filepath.Join(dir, "node-b.toml")); mode != 0o640 {
		t.Errorf("node-b.toml mode = %04o, want 0640", mode)
	}
	if mode := modeOf(t, filepath.Join(dir, "other.toml")); mode != 0o644 {
		t.Errorf("a file that is not node-*.toml was changed to %04o", mode)
	}
	if mode := modeOf(t, filepath.Join(dir, "node-a.toml")); mode != 0o644 {
		t.Errorf("node-a.toml with no secret was changed to %04o", mode)
	}
}

func TestRestrictConfigSecretFileRefusesLink(t *testing.T) {
	stubDaemonAccount(t, os.Getgid(), true)
	target := writeNodeTOML(t, secretTOML, 0o644)
	link := filepath.Join(t.TempDir(), "link.toml")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if err := restrictConfigSecretFile(link, os.Getgid()); err == nil {
		t.Fatal("a symbolic link was followed")
	}
	if mode := modeOf(t, target); mode != 0o644 {
		t.Fatalf("link target changed to %04o", mode)
	}
}
