//go:build unix

package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/config/settings"
	"github.com/BSVanon/Anvil/internal/doctor"
)

var rootWriterNow = time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)

type rootObservationFileForTest struct {
	Version     int             `json:"version"`
	GeneratedAt int64           `json:"generated_at"`
	Results     []doctor.Result `json:"results"`
}

func readWrittenRootObservation(t *testing.T, path string) (rootObservationFileForTest, os.FileInfo, string) {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var file rootObservationFileForTest
	if err := json.Unmarshal(raw, &file); err != nil {
		t.Fatal(err)
	}
	return file, info, string(raw)
}

func TestWriteRootObservationsWritesOneSanitizedFilePerNode(t *testing.T) {
	deps, node := healthyRootDoctorDeps(t)
	if _, err := os.Stat(deps.observationDir); !os.IsNotExist(err) {
		t.Fatalf("observation dir exists before the first run: %v", err)
	}
	if err := writeRootObservations(deps, rootWriterNow); err != nil {
		t.Fatal(err)
	}
	dirInfo, err := os.Lstat(deps.observationDir)
	if err != nil || !dirInfo.IsDir() || dirInfo.Mode().Perm() != 0o755 {
		t.Fatalf("dir = %v %v, want a 0755 directory", dirInfo, err)
	}
	path := doctor.RootObservationPath(deps.observationDir, node.ConfigPath)
	file, info, raw := readWrittenRootObservation(t, path)
	if info.Mode().Perm() != 0o644 || !info.Mode().IsRegular() || int(info.Sys().(*syscall.Stat_t).Uid) != deps.scope.UID {
		t.Fatalf("file mode %v owner %d, want 0644 owned by the scope user", info.Mode(), info.Sys().(*syscall.Stat_t).Uid)
	}
	if file.Version != 1 || file.GeneratedAt != rootWriterNow.Unix() || len(file.Results) != 12 {
		t.Fatalf("file = %+v", file)
	}
	if strings.Contains(raw, deps.auto.scope.Path) || strings.Contains(raw, node.ConfigPath) || strings.Contains(raw, node.DataDir) {
		t.Fatalf("file holds a path: %s", raw)
	}
	entries, err := os.ReadDir(deps.observationDir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("observation dir entries = %v %v, want only the node's file (no temp left)", entries, err)
	}
	// The daemon's reader accepts what the writer wrote.
	observed, rows := doctor.ReadRootObservation(deps.scope, path, rootWriterNow.Add(time.Minute), nil)
	if len(observed) != 12 || len(rows) != 1 || rows[0].Status != doctor.StatusOK {
		t.Fatalf("read back observed=%d rows=%+v", len(observed), rows)
	}
}

func TestWriteRootObservationsKeysEachNodeByItsConfigPath(t *testing.T) {
	deps, node := healthyRootDoctorDeps(t)
	addAutoTestUnit(t, deps.auto.paths.systemdDir, "anvil-b", filepath.Join(deps.auto.scope.Path, "data-b"))
	if err := writeRootObservations(deps, rootWriterNow); err != nil {
		t.Fatal(err)
	}
	nodes, _, err := rootObservationNodes(deps.auto)
	if err != nil || len(nodes) != 2 {
		t.Fatalf("nodes = %+v err=%v", nodes, err)
	}
	for _, each := range nodes {
		file, _, _ := readWrittenRootObservation(t, doctor.RootObservationPath(deps.observationDir, each.ConfigPath))
		for _, result := range file.Results {
			if unit, ok := result.Fields["unit"].(string); ok && unit != each.Service+".service" {
				t.Fatalf("%s file names unit %s", each.Service, unit)
			}
		}
	}
	if nodes[0].ConfigPath != node.ConfigPath {
		t.Fatalf("first node = %+v, want %+v", nodes[0], node)
	}
}

func TestWriteRootObservationsRedactsTheNodesSecrets(t *testing.T) {
	deps, node := healthyRootDoctorDeps(t)
	const wif = "KwSecretIdentityForRootObservation0000000000000000000"
	envPath := strings.TrimSuffix(node.ConfigPath, filepath.Ext(node.ConfigPath)) + ".env"
	if err := os.WriteFile(envPath, []byte("ANVIL_IDENTITY_WIF="+wif+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// A probe that echoes a secret into a field: the writer must redact it.
	deps.serviceStatus = func(string) string { return "active" }
	node.Service = wif
	box := observeRootDoctorBox(deps)
	raw, err := doctor.EncodeRootObservation(rootDoctorResults(deps, box, node), rootObservationSecrets(nil, node.ConfigPath), rootWriterNow)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), wif) {
		t.Fatalf("the identity leaked into the file: %s", raw)
	}
	secrets := rootObservationSecrets(nil, node.ConfigPath)
	if len(secrets) != 2 || secrets[0] != wif || secrets[1] == "" {
		t.Fatalf("secrets = %d values, want the WIF and its derived token", len(secrets))
	}
}

func TestWriteRootObservationsRemovesTheFileWhenTheKnobIsOff(t *testing.T) {
	for _, layer := range []string{"base", "overlay"} {
		t.Run(layer, func(t *testing.T) {
			deps, node := healthyRootDoctorDeps(t)
			if err := writeRootObservations(deps, rootWriterNow); err != nil {
				t.Fatal(err)
			}
			path := doctor.RootObservationPath(deps.observationDir, node.ConfigPath)
			if _, err := os.Stat(path); err != nil {
				t.Fatal(err)
			}
			off := "[ops]\nroot_observation = false\n"
			if layer == "base" {
				if err := os.WriteFile(node.ConfigPath, []byte("[node]\ndata_dir = \""+node.DataDir+"\"\n"+off), 0o600); err != nil {
					t.Fatal(err)
				}
			} else if err := os.WriteFile(filepath.Join(node.DataDir, settings.OverlayFileName), []byte(off), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := writeRootObservations(deps, rootWriterNow); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Lstat(path); !os.IsNotExist(err) {
				t.Fatalf("file still present with the knob off: %v", err)
			}
			if err := writeRootObservations(deps, rootWriterNow); err != nil {
				t.Fatalf("a second run with no file: %v", err)
			}
		})
	}
}

// The writer refuses a directory it cannot trust: another owner, a link, or
// a group or other write bit.
func TestWriteRootObservationsRefusesAnUntrustedDirectory(t *testing.T) {
	cases := map[string]func(t *testing.T, dir string){
		"group-writable": func(t *testing.T, dir string) {
			mkdirMode(t, dir, 0o775)
		},
		"other-writable": func(t *testing.T, dir string) {
			mkdirMode(t, dir, 0o757)
		},
		"symlink": func(t *testing.T, dir string) {
			real := filepath.Join(filepath.Dir(dir), "real")
			mkdirMode(t, real, 0o755)
			if err := os.Symlink(real, dir); err != nil {
				t.Fatal(err)
			}
		},
	}
	for name, prepare := range cases {
		t.Run(name, func(t *testing.T) {
			deps, node := healthyRootDoctorDeps(t)
			mkdirMode(t, filepath.Dir(deps.observationDir), 0o755)
			prepare(t, deps.observationDir)
			if err := writeRootObservations(deps, rootWriterNow); err == nil {
				t.Fatal("the writer used an untrusted directory")
			}
			resolved, _ := filepath.EvalSymlinks(deps.observationDir)
			if _, err := os.Stat(doctor.RootObservationPath(resolved, node.ConfigPath)); !os.IsNotExist(err) {
				t.Fatalf("a file was written: %v", err)
			}
		})
	}
	t.Run("another owner", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("needs a non-root test user")
		}
		deps, _ := healthyRootDoctorDeps(t)
		mkdirMode(t, filepath.Dir(deps.observationDir), 0o755)
		mkdirMode(t, deps.observationDir, 0o755)
		deps.scope.UID = os.Geteuid() + 1
		if err := writeRootObservations(deps, rootWriterNow); err == nil {
			t.Fatal("the writer used a directory owned by another account")
		}
	})
}

func mkdirMode(t *testing.T, dir string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, mode); err != nil {
		t.Fatal(err)
	}
}

func TestWriteRootObservationRefusesWithoutRoot(t *testing.T) {
	previous := effectiveUID
	effectiveUID = func() int { return 1000 }
	t.Cleanup(func() { effectiveUID = previous })
	stderr, code := runCaptured(t, func() { cmdDoctor([]string{"--write-root-observation"}) })
	if code != 1 || !strings.Contains(stderr, rootObservationRefusal) {
		t.Fatalf("code=%d stderr=%q", code, stderr)
	}
	if !strings.Contains(rootObservationRefusal, "requires root") {
		t.Fatal("refusal is not the fixed root message")
	}
}

// Without root the doctor runs write nothing and print exactly as before.
func TestFinishDoctorRootObservationIsSilentWithoutRoot(t *testing.T) {
	previous := effectiveUID
	effectiveUID = func() int { return 1000 }
	t.Cleanup(func() { effectiveUID = previous })
	out := captureStdout(t, func() { finishDoctorRootObservation(true) })
	if out != "" {
		t.Fatalf("stdout = %q", out)
	}
	if rows := cliRootObservation("/etc/anvil/node-a.toml", nil); rows != nil {
		t.Fatalf("rows without root = %v", rows)
	}
}
