package gossip

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func fileSize(t *testing.T, path string) int64 {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}
	return info.Size()
}

func TestConnectionLogRotatesToOneFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "connections.jsonl")
	const limit = 4096
	log, err := NewConnectionLog(path, 5, WithMaxFileBytes(limit))
	if err != nil {
		t.Fatal(err)
	}
	reason := strings.Repeat("r", 300)
	for i := 0; i < 100; i++ { // roughly 8 caps worth: several rotations
		log.Record(ConnectionEvent{Event: "rejected", Reason: reason})
		if got := fileSize(t, path); got > limit {
			t.Fatalf("after event %d the live file is %d bytes, over the cap %d", i, got, limit)
		}
	}
	if got := fileSize(t, path+".1"); got > limit || got == 0 {
		t.Fatalf("rotated file is %d bytes, want 1..%d", got, limit)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 {
		names := []string{}
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Fatalf("want exactly the live file and one rotated file, got %v", names)
	}
	if len(log.Recent(0)) != 5 {
		t.Fatalf("in-memory tail changed: %d", len(log.Recent(0)))
	}
}

func TestConnectionLogZeroCapWritesNoFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "mesh", "connections.jsonl")
	log, err := NewConnectionLog(path, 5, WithMaxFileBytes(0))
	if err != nil {
		t.Fatal(err)
	}
	log.Record(ConnectionEvent{Event: "connected"})
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("a zero cap must write no file, stat err = %v", err)
	}
	if _, err := os.Stat(path + ".1"); !os.IsNotExist(err) {
		t.Fatalf("a zero cap must write no rotated file, stat err = %v", err)
	}
	if got := log.Recent(0); len(got) != 1 || got[0].Event != "connected" {
		t.Fatalf("the in-memory tail must keep working: %+v", got)
	}
}

func TestConnectionLogNewFileIsPrivateExistingModeKept(t *testing.T) {
	dir := t.TempDir()
	fresh := filepath.Join(dir, "fresh.jsonl")
	if _, err := NewConnectionLog(fresh, 5); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(fresh)
	if err != nil {
		t.Fatal(err)
	}
	if mode := info.Mode().Perm(); mode != 0o600 {
		t.Fatalf("new file mode = %o, want 600", mode)
	}
	old := filepath.Join(dir, "old.jsonl")
	if err := os.WriteFile(old, []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(old, 0o644); err != nil {
		t.Fatal(err)
	}
	log, err := NewConnectionLog(old, 5)
	if err != nil {
		t.Fatal(err)
	}
	log.Record(ConnectionEvent{Event: "connected"})
	info, err = os.Stat(old)
	if err != nil {
		t.Fatal(err)
	}
	if mode := info.Mode().Perm(); mode != 0o644 {
		t.Fatalf("existing file mode changed to %o", mode)
	}
}

// A rotation that cannot rename must not block Record or the in-memory tail.
func TestConnectionLogRotationFailureKeepsRecording(t *testing.T) {
	logs := captureLog(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "connections.jsonl")
	log, err := NewConnectionLog(path, 5, WithMaxFileBytes(512))
	if err != nil {
		t.Fatal(err)
	}
	// A non-empty directory at the rotated path makes the rename fail.
	rotated := path + ".1"
	if err := os.MkdirAll(filepath.Join(rotated, "keep"), 0o755); err != nil {
		t.Fatal(err)
	}
	reason := strings.Repeat("r", 200)
	for i := 0; i < 20; i++ {
		log.Record(ConnectionEvent{Event: "rejected", Reason: reason})
	}
	if got := len(log.Recent(0)); got != 5 {
		t.Fatalf("in-memory tail has %d events, want 5", got)
	}
	if got := fileSize(t, path); got > 512 {
		t.Fatalf("live file is %d bytes, over the cap while rotation fails", got)
	}
	if !log.rotateWarned {
		t.Fatal("the failure was not noted")
	}
	output := logs.String()
	if strings.Count(output, "rotation failed") != 1 || strings.Contains(output, path) {
		t.Fatalf("expected one rotation warning without the path, got %q", output)
	}
}

func TestConnectionLogConcurrentRecordAcrossRotation(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "connections.jsonl")
	const limit = 8192
	log, err := NewConnectionLog(path, 20, WithMaxFileBytes(limit))
	if err != nil {
		t.Fatal(err)
	}
	reason := strings.Repeat("r", 100)
	var wg sync.WaitGroup
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 100; i++ {
				log.Record(ConnectionEvent{Event: "connected", Reason: reason})
				_ = log.Recent(3)
			}
		}()
	}
	wg.Wait()
	if got := fileSize(t, path); got > limit {
		t.Fatalf("live file is %d bytes, over the cap %d", got, limit)
	}
	if got := fileSize(t, path+".1"); got > limit {
		t.Fatalf("rotated file is %d bytes, over the cap %d", got, limit)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 2 {
		t.Fatalf("want two files, got %d", len(entries))
	}
}
