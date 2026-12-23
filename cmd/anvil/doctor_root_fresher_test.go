//go:build unix

package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/diagnostics"
	"github.com/BSVanon/Anvil/internal/doctor"
)

func rootRowStatus(t *testing.T, file rootObservationFileForTest, id string) doctor.Status {
	t.Helper()
	for _, result := range file.Results {
		if result.ID == id {
			return result.Status
		}
	}
	t.Fatalf("no %s row", id)
	return ""
}

// Two runs finishing out of order: the run that started later wrote first,
// and the slow earlier run, finishing after it, does not replace its file.
func TestWriteRootObservationsNeverReplacesAFresherFile(t *testing.T) {
	deps, node := healthyRootDoctorDeps(t)
	path := doctor.RootObservationPath(deps.observationDir, node.ConfigPath)
	later := rootWriterNow.Add(5 * time.Minute)
	if err := writeRootObservations(deps, later); err != nil {
		t.Fatal(err)
	}
	slow := deps
	slow.findOrphans = func() ([]diagnostics.AnvilProcess, error) {
		return []diagnostics.AnvilProcess{{PID: 7, CmdLine: "anvil"}}, nil
	}
	if err := writeRootObservations(slow, rootWriterNow); err != nil {
		t.Fatal(err)
	}
	file, _, _ := readWrittenRootObservation(t, path)
	if file.GeneratedAt != later.Unix() || rootRowStatus(t, file, "process.orphan") != doctor.StatusOK {
		t.Fatalf("the slow run replaced the fresher file: generated_at=%d orphan=%s", file.GeneratedAt, rootRowStatus(t, file, "process.orphan"))
	}
	// A run that starts after the file's run replaces it as usual.
	next := later.Add(15 * time.Minute)
	if err := writeRootObservations(slow, next); err != nil {
		t.Fatal(err)
	}
	file, _, _ = readWrittenRootObservation(t, path)
	if file.GeneratedAt != next.Unix() || rootRowStatus(t, file, "process.orphan") != doctor.StatusFail {
		t.Fatalf("a later run did not replace the file: generated_at=%d", file.GeneratedAt)
	}
}

// A file dated far beyond any run that could overlap this one (the clock was
// set back) is replaced, not kept until the clock catches up.
func TestWriteRootObservationsReplacesAFileFromTheFarFuture(t *testing.T) {
	deps, node := healthyRootDoctorDeps(t)
	path := doctor.RootObservationPath(deps.observationDir, node.ConfigPath)
	if err := writeRootObservations(deps, rootWriterNow.Add(3*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := writeRootObservations(deps, rootWriterNow); err != nil {
		t.Fatal(err)
	}
	if file, _, _ := readWrittenRootObservation(t, path); file.GeneratedAt != rootWriterNow.Unix() {
		t.Fatalf("generated_at = %d, want this run's %d", file.GeneratedAt, rootWriterNow.Unix())
	}
}

// A temp file a crashed run left in the observation directory is removed by
// the next run; a recent one (a write in progress), a file without the temp
// name and a link are left alone.
func TestWriteRootObservationsRemovesStaleTempFiles(t *testing.T) {
	deps, node := healthyRootDoctorDeps(t)
	mkdirMode(t, filepath.Dir(deps.observationDir), 0o755)
	mkdirMode(t, deps.observationDir, 0o755)
	stale := filepath.Join(deps.observationDir, ".status-0123456789abcdef0123456789abcdef")
	recent := filepath.Join(deps.observationDir, ".status-fedcba9876543210fedcba9876543210")
	other := filepath.Join(deps.observationDir, "notes.txt")
	link := filepath.Join(deps.observationDir, ".status-00000000000000000000000000000000")
	for _, path := range []string{stale, recent, other} {
		if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(other, link); err != nil {
		t.Fatal(err)
	}
	old := rootWriterNow.Add(-2 * time.Hour)
	for _, path := range []string{stale, other} {
		if err := os.Chtimes(path, old, old); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chtimes(recent, rootWriterNow.Add(-time.Minute), rootWriterNow.Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := writeRootObservations(deps, rootWriterNow); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(stale); !os.IsNotExist(err) {
		t.Fatalf("the stale temp file is still there: %v", err)
	}
	for _, path := range []string{recent, other, link, doctor.RootObservationPath(deps.observationDir, node.ConfigPath)} {
		if _, err := os.Lstat(path); err != nil {
			t.Fatalf("%s was removed: %v", filepath.Base(path), err)
		}
	}
}
