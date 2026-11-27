package main

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

type identityFileSnapshot struct {
	data     []byte
	mode     os.FileMode
	uid, gid uint32
}

func snapshotIdentityTestLayout(t *testing.T, root string, names ...string) map[string]identityFileSnapshot {
	t.Helper()
	result := map[string]identityFileSnapshot{}
	for _, name := range names {
		path := filepath.Join(root, name)
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		stat := info.Sys().(*syscall.Stat_t)
		result[name] = identityFileSnapshot{data: data, mode: info.Mode().Perm(), uid: stat.Uid, gid: stat.Gid}
	}
	return result
}

func assertIdentityTestSnapshot(t *testing.T, root string, want map[string]identityFileSnapshot) {
	t.Helper()
	for name, expected := range want {
		path := filepath.Join(root, name)
		data, err := os.ReadFile(path)
		if err != nil {
			t.Errorf("read %s: %v", name, err)
			continue
		}
		info, err := os.Stat(path)
		if err != nil {
			t.Errorf("stat %s: %v", name, err)
			continue
		}
		stat := info.Sys().(*syscall.Stat_t)
		if !bytes.Equal(data, expected.data) || info.Mode().Perm() != expected.mode || stat.Uid != expected.uid || stat.Gid != expected.gid {
			t.Errorf("%s was not fully restored", name)
		}
	}
}

func TestIdentityRollbackAtEveryWrite(t *testing.T) {
	for failAt := 1; failAt <= 3; failAt++ {
		t.Run(string(rune('0'+failAt)), func(t *testing.T) {
			installIdentityTestSeams(t)
			base := t.TempDir()
			bundle := filepath.Join(base, "node.identity")
			exportIdentityTestBundle(t, filepath.Join(base, "source"), bundle, "a")
			target := filepath.Join(base, "target")
			oldWIF, oldPub := testIdentityKey(t)
			writeIdentityLayout(t, target, "a", "gateway", oldWIF, true)
			want := snapshotIdentityTestLayout(t, target, "node-a.env", "node-a.toml", "gateway-sites.conf")
			identityConfigRoot = target
			calls := 0
			identityWriteTarget = func(path string, data []byte, mode os.FileMode, owner identityOwner) error {
				calls++
				if calls == failAt {
					return errors.New("injected write failure")
				}
				return writeIdentityTarget(path, data, mode, owner)
			}
			identityVerify = func(_ []byte, expected string) error {
				if expected != oldPub {
					return errors.New("wrong rollback key")
				}
				return nil
			}
			var output bytes.Buffer
			if _, err := importIdentity(identityImportOptions{Bundle: bundle, Yes: true}, []byte(testIdentityPassphrase), nil, &output); err == nil {
				t.Fatal("write failure was ignored")
			}
			assertIdentityTestSnapshot(t, target, want)
			if !strings.Contains(output.String(), "previous identity and settings were restored") {
				t.Fatalf("rollback result missing: %s", output.String())
			}
		})
	}
}

func TestIdentityRollbackRestartAndStatusFailuresRemoveNewSites(t *testing.T) {
	for _, failure := range []string{"restart", "status"} {
		t.Run(failure, func(t *testing.T) {
			installIdentityTestSeams(t)
			base := t.TempDir()
			bundle := filepath.Join(base, "node.identity")
			exportIdentityTestBundle(t, filepath.Join(base, "source"), bundle, "a")
			target := filepath.Join(base, "target")
			oldWIF, oldPub := testIdentityKey(t)
			writeIdentityLayout(t, target, "a", "gateway", oldWIF, false)
			want := snapshotIdentityTestLayout(t, target, "node-a.env", "node-a.toml")
			identityConfigRoot = target
			restarts, verifies := 0, 0
			identityRestart = func(string) error {
				restarts++
				if failure == "restart" && restarts == 1 {
					return errors.New("injected restart failure")
				}
				return nil
			}
			identityVerify = func(_ []byte, expected string) error {
				verifies++
				if failure == "status" && verifies == 1 {
					return errors.New("injected status failure")
				}
				if expected != oldPub {
					return errors.New("rollback checked wrong key")
				}
				return nil
			}
			if _, err := importIdentity(identityImportOptions{Bundle: bundle, Yes: true}, []byte(testIdentityPassphrase), nil, io.Discard); err == nil {
				t.Fatal("injected failure was ignored")
			}
			assertIdentityTestSnapshot(t, target, want)
			if _, err := os.Lstat(filepath.Join(target, "gateway-sites.conf")); !os.IsNotExist(err) {
				t.Fatalf("new sites file survived rollback: %v", err)
			}
		})
	}
}

func TestIdentityRollbackFailurePrintsManualCommands(t *testing.T) {
	installIdentityTestSeams(t)
	base := t.TempDir()
	bundle := filepath.Join(base, "node.identity")
	exportIdentityTestBundle(t, filepath.Join(base, "source"), bundle, "a")
	target := filepath.Join(base, "target")
	oldWIF, _ := testIdentityKey(t)
	writeIdentityLayout(t, target, "a", "gateway", oldWIF, false)
	identityConfigRoot = target
	identityVerify = func([]byte, string) error { return errors.New("injected identity failure") }
	restarts := 0
	identityRestart = func(string) error {
		restarts++
		if restarts == 2 {
			return errors.New("injected rollback restart failure")
		}
		return nil
	}
	var output bytes.Buffer
	if _, err := importIdentity(identityImportOptions{Bundle: bundle, Yes: true}, []byte(testIdentityPassphrase), nil, &output); err == nil {
		t.Fatal("rollback failure returned success")
	}
	text := output.String()
	for _, part := range []string{"AUTOMATIC ROLLBACK FAILED", "Target:", "Backup:", "cp --", "chmod", "chown", "rm -f", "systemctl restart"} {
		if !strings.Contains(text, part) {
			t.Fatalf("manual block lacks %q:\n%s", part, text)
		}
	}
}

func TestIdentityChownFailureAbortsAndRestores(t *testing.T) {
	installIdentityTestSeams(t)
	base := t.TempDir()
	bundle := filepath.Join(base, "node.identity")
	exportIdentityTestBundle(t, filepath.Join(base, "source"), bundle, "a")
	target := filepath.Join(base, "target")
	wif, _ := testIdentityKey(t)
	want := writeIdentityLayout(t, target, "a", "gateway", wif, true)
	identityConfigRoot = target
	calls := 0
	identityApplyOwner = func(f *os.File, owner identityOwner) error {
		calls++
		if calls == 4 {
			return errors.New("injected chown failure")
		}
		return applyIdentityOwner(f, owner)
	}
	if _, err := importIdentity(identityImportOptions{Bundle: bundle, Yes: true}, []byte(testIdentityPassphrase), nil, io.Discard); err == nil {
		t.Fatal("chown failure was ignored")
	}
	assertIdentityFilesEqual(t, target, want)
}
