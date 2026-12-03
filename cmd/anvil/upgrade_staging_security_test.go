package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestUpgradeBinaryFixedStagingNamesNeverFollowLinks(t *testing.T) {
	for _, suffix := range []string{".new", ".bak"} {
		for _, kind := range []string{"symlink", "hardlink"} {
			t.Run(strings.TrimPrefix(suffix, ".")+"_"+kind, func(t *testing.T) {
				dir := t.TempDir()
				destination := filepath.Join(dir, "anvil")
				source := filepath.Join(dir, "verified")
				victim := filepath.Join(dir, "victim")
				if err := os.WriteFile(destination, []byte("old binary"), 0755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(source, []byte("new binary"), 0755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(victim, []byte("do not change"), 0600); err != nil {
					t.Fatal(err)
				}
				fixed := destination + suffix
				var err error
				if kind == "symlink" {
					err = os.Symlink(victim, fixed)
				} else {
					err = os.Link(victim, fixed)
				}
				if err != nil {
					t.Fatal(err)
				}
				if _, err := installUpgradeBinary(source, dir, ""); err != nil {
					t.Fatal(err)
				}
				assertFileContents(t, victim, "do not change")
				assertFileContents(t, destination, "new binary")
				if suffix == ".bak" {
					assertFileContents(t, fixed, "old binary")
				}
			})
		}
	}
}

func TestUnitRewriteFixedNewNameNeverFollowsLinks(t *testing.T) {
	for _, rewrite := range []struct {
		name string
		run  func(*testing.T, string, string) int
	}{
		{"doctor hook", func(t *testing.T, dir, unitPath string) int {
			unit := strings.Replace(renderUnit("a", dir, dir, "/opt/anvil"), "ExecStartPre=/opt/anvil/anvil doctor --locks-only\n", "", 1)
			if err := os.WriteFile(unitPath, []byte(unit), 0644); err != nil {
				t.Fatal(err)
			}
			return ensureExecStartPreHookIn(dir)
		}},
		{"gateway capability", func(t *testing.T, dir, unitPath string) int {
			unit := strings.Replace(renderUnit("a", dir, dir, "/opt/anvil"), gatewayCapabilityReset+"\n", "", 1)
			if err := os.WriteFile(unitPath, []byte(unit), 0644); err != nil {
				t.Fatal(err)
			}
			config := "[gateway]\nenabled = true\n"
			if err := os.WriteFile(filepath.Join(dir, "node-a.toml"), []byte(config), 0644); err != nil {
				t.Fatal(err)
			}
			return ensureGatewayCapabilitiesIn(dir)
		}},
	} {
		for _, kind := range []string{"symlink", "hardlink"} {
			t.Run(rewrite.name+"_"+kind, func(t *testing.T) {
				dir := t.TempDir()
				unitPath := filepath.Join(dir, "anvil-a.service")
				victim := filepath.Join(dir, "victim")
				if err := os.WriteFile(victim, []byte("do not change"), 0600); err != nil {
					t.Fatal(err)
				}
				fixed := unitPath + ".new"
				var err error
				if kind == "symlink" {
					err = os.Symlink(victim, fixed)
				} else {
					err = os.Link(victim, fixed)
				}
				if err != nil {
					t.Fatal(err)
				}
				if modified := rewrite.run(t, dir, unitPath); modified != 1 {
					t.Fatalf("modified=%d", modified)
				}
				assertFileContents(t, victim, "do not change")
			})
		}
	}
}

func assertFileContents(t *testing.T, path, want string) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil || string(raw) != want {
		t.Fatalf("%s content=%q err=%v want=%q", path, raw, err, want)
	}
}
