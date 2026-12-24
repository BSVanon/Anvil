package gossip

import (
	"bytes"
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const boundaryTimestamp = "2026-01-01T00:00:00Z"

func boundaryEvent() ConnectionEvent {
	return ConnectionEvent{Timestamp: boundaryTimestamp, Event: "connected", Endpoint: "wss://peer.example/mesh"}
}

func boundaryLineLen(t *testing.T) int64 {
	t.Helper()
	b, err := json.Marshal(boundaryEvent())
	if err != nil {
		t.Fatal(err)
	}
	return int64(len(b)) + 1
}

func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	return &buf
}

// A file that holds exactly the cap is not rotated (the test is "would pass"),
// and N events of a known size rotate once per cap, not once per event.
func TestConnectionLogRotatesOncePerCapNotPerEvent(t *testing.T) {
	line := boundaryLineLen(t)
	path := filepath.Join(t.TempDir(), "connections.jsonl")
	cl, err := NewConnectionLog(path, 5, WithMaxFileBytes(3*line))
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		cl.Record(boundaryEvent())
	}
	if cl.rotations != 0 || fileSize(t, path) != 3*line {
		t.Fatalf("a file exactly at the cap must not rotate: rotations=%d size=%d cap=%d", cl.rotations, fileSize(t, path), 3*line)
	}
	for i := 3; i < 10; i++ {
		cl.Record(boundaryEvent())
	}
	if cl.rotations != 3 {
		t.Fatalf("10 events of %d bytes under a cap of 3 lines rotated %d times, want 3", line, cl.rotations)
	}
	if got := fileSize(t, path); got != line {
		t.Fatalf("live file is %d bytes, want one line (%d)", got, line)
	}
	if got := fileSize(t, path+".1"); got != 3*line {
		t.Fatalf("rotated file is %d bytes, want three lines (%d)", got, 3*line)
	}
}

func TestConnectionLogOversizeLineIsSkippedAndLoggedOnce(t *testing.T) {
	line := boundaryLineLen(t)
	buf := captureLog(t)
	path := filepath.Join(t.TempDir(), "connections.jsonl")
	cl, err := NewConnectionLog(path, 5, WithMaxFileBytes(line-1))
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		cl.Record(boundaryEvent())
	}
	if got := fileSize(t, path); got != 0 {
		t.Fatalf("an event over the cap was written: %d bytes", got)
	}
	if cl.rotations != 0 {
		t.Fatalf("rotations = %d, want 0", cl.rotations)
	}
	if n := strings.Count(buf.String(), "is over mesh.connection_log_max_bytes"); n != 1 {
		t.Fatalf("oversize event logged %d times, want once: %q", n, buf.String())
	}
	if got := len(cl.Recent(0)); got != 3 {
		t.Fatalf("in-memory tail has %d events, want 3", got)
	}
}

// The size found at startup drives the first rotation.
func TestConnectionLogStartupSizeDrivesRotation(t *testing.T) {
	line := boundaryLineLen(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "connections.jsonl")
	// Make the existing file exactly 3 lines of the known length.
	old := bytes.Repeat(append(bytes.Repeat([]byte("o"), int(line-1)), '\n'), 3)
	if err := os.WriteFile(path, old, 0o600); err != nil {
		t.Fatal(err)
	}
	cl, err := NewConnectionLog(path, 5, WithMaxFileBytes(3*line))
	if err != nil {
		t.Fatal(err)
	}
	cl.Record(boundaryEvent())
	if cl.rotations != 1 {
		t.Fatalf("rotations = %d, want 1", cl.rotations)
	}
	if got, err := os.ReadFile(path + ".1"); err != nil || !bytes.Equal(got, old) {
		t.Fatalf("rotated file does not hold the old file whole: err=%v len=%d", err, len(got))
	}
	if got := fileSize(t, path); got != line {
		t.Fatalf("live file is %d bytes, want %d", got, line)
	}
}

// A live file removed behind the log's back must not stop it writing.
func TestConnectionLogToleratesLiveFileRemovedBeforeRotation(t *testing.T) {
	line := boundaryLineLen(t)
	path := filepath.Join(t.TempDir(), "connections.jsonl")
	cl, err := NewConnectionLog(path, 5, WithMaxFileBytes(2*line))
	if err != nil {
		t.Fatal(err)
	}
	cl.Record(boundaryEvent())
	cl.Record(boundaryEvent())
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	cl.Record(boundaryEvent())
	if got := fileSize(t, path); got != line {
		t.Fatalf("live file is %d bytes after the file was removed, want %d", got, line)
	}
	if cl.rotateWarned {
		t.Fatal("a missing live file is not a rotation failure")
	}
}
