package gossip

import (
	"bytes"
	"os"
	"path/filepath"
	"strconv"
	"testing"
)

// legacyLine is one fixed-width JSONL line (100 bytes with the newline).
func legacyLine(i int) []byte {
	n := strconv.Itoa(1000000 + i)
	return []byte(`{"event":"x","reason":"line-` + n + `-` + string(bytes.Repeat([]byte("p"), 100-len(`{"event":"x","reason":"line--"}`)-len(n)-1)) + `"}` + "\n")
}

// An upgraded node can hold a huge file written by the previous release. The
// first Record must cut it, not keep it whole as the rotated file.
func TestConnectionLogLegacyOverCapFileIsCut(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "connections.jsonl")
	const lines = 100 << 20 / 100
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < lines; i++ {
		if _, err := f.Write(legacyLine(i)); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	cl, err := NewConnectionLog(path, 5)
	if err != nil {
		t.Fatal(err)
	}
	cl.Record(ConnectionEvent{Event: "connected"})

	live, rotated := fileSize(t, path), fileSize(t, path+".1")
	if total := live + rotated; total > 2*DefaultConnectionLogMaxBytes {
		t.Fatalf("live %d + rotated %d = %d bytes, over twice the cap", live, rotated, total)
	}
	if rotated == 0 || rotated > DefaultConnectionLogMaxBytes {
		t.Fatalf("rotated file is %d bytes, want 1..cap", rotated)
	}
	body, err := os.ReadFile(path + ".1")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(body, []byte(`{"event":"x","reason":"line-`)) || body[len(body)-1] != '\n' {
		t.Fatalf("rotated file does not start at a line boundary: %q", body[:40])
	}
	if want := legacyLine(lines - 1); !bytes.HasSuffix(body, want) {
		t.Fatal("rotated file does not end with the last legacy line")
	}
	if bytes.Count(body, []byte("\n")) != len(body)/100 {
		t.Fatal("rotated file holds a partial line")
	}
	info, err := os.Stat(path + ".1")
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("rotated file mode = %o, want 600", info.Mode().Perm())
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 2 {
		t.Fatalf("want two files, got %d", len(entries))
	}
}

// A file with no newline in its last cap bytes keeps nothing as the rotated file.
func TestConnectionLogLegacyOverCapWithoutNewlineIsDropped(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "connections.jsonl")
	if err := os.WriteFile(path, bytes.Repeat([]byte("x"), 5000), 0o644); err != nil {
		t.Fatal(err)
	}
	cl, err := NewConnectionLog(path, 5, WithMaxFileBytes(1024))
	if err != nil {
		t.Fatal(err)
	}
	cl.Record(ConnectionEvent{Event: "connected"})
	if got := fileSize(t, path+".1"); got != 0 {
		t.Fatalf("rotated file is %d bytes, want 0", got)
	}
	if got := fileSize(t, path); got == 0 || got > 1024 {
		t.Fatalf("live file is %d bytes", got)
	}
}

// When the cut fails (the rotated path cannot be replaced), the old bytes are
// dropped, not kept unbounded, and the new event is still written.
func TestConnectionLogLegacyCutFailureDropsOldBytes(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "connections.jsonl")
	if err := os.WriteFile(path, bytes.Repeat([]byte("x\n"), 4000), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(path+".1", "keep"), 0o755); err != nil {
		t.Fatal(err)
	}
	cl, err := NewConnectionLog(path, 5, WithMaxFileBytes(1024))
	if err != nil {
		t.Fatal(err)
	}
	cl.Record(ConnectionEvent{Event: "connected"})
	if got := fileSize(t, path); got == 0 || got > 1024 {
		t.Fatalf("live file is %d bytes after the dropped cut", got)
	}
	if !cl.rotateWarned {
		t.Fatal("the failed cut was not noted")
	}
}
