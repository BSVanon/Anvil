//go:build linux

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDeployRefusesSymlinkedDirectories(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "target")
	if err := os.Mkdir(target, 0700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{link, filepath.Join(link, "child")} {
		if err := makeDeployDir(path, 0755); err == nil || !strings.Contains(err.Error(), "symlink") {
			t.Errorf("makeDeployDir(%q) = %v, want symlink refusal", path, err)
		}
	}
	if _, err := os.Lstat(filepath.Join(target, "child")); !os.IsNotExist(err) {
		t.Errorf("symlink target child exists or could not be checked: %v", err)
	}
}

func TestDeployDirectorySwapLeavesReplacementMode(t *testing.T) {
	for _, symlink := range []bool{false, true} {
		name := "directory"
		if symlink {
			name = "symlink"
		}
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			path := filepath.Join(root, "deploy")
			replacement := filepath.Join(root, "replacement")
			if err := os.Mkdir(replacement, 0750); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(replacement, 0750); err != nil {
				t.Fatal(err)
			}
			chmod := deployDirChmod
			t.Cleanup(func() { deployDirChmod = chmod })
			deployDirChmod = func(fd int, mode uint32) error {
				// A simultaneous writer occupies the deploy path after mkdir.
				// The baseline creates directly at that path.
				if _, err := os.Lstat(path); err == nil {
					if err := os.Rename(path, filepath.Join(root, "original")); err != nil {
						t.Fatal(err)
					}
				}
				if symlink {
					if err := os.Symlink(replacement, path); err != nil {
						t.Fatal(err)
					}
				} else {
					if err := os.Rename(replacement, path); err != nil {
						t.Fatal(err)
					}
				}
				return chmod(fd, mode)
			}
			err := makeDeployDir(path, 0755)
			check := path
			if symlink {
				check = replacement
				if err == nil || !strings.Contains(err.Error(), "symlink") {
					t.Errorf("concurrent symlink = %v, want refusal", err)
				}
			} else if err != nil {
				t.Errorf("existing replacement directory = %v", err)
			}
			info, err := os.Lstat(check)
			if err != nil {
				t.Fatal(err)
			}
			if got := info.Mode().Perm(); got != 0750 {
				t.Errorf("replacement mode = %04o, want 0750", got)
			}
		})
	}
}
