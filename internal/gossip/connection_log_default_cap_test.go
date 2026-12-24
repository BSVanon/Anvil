package gossip

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestConnectionLogFileStaysUnderDefaultCap writes well past eight MiB through
// the default constructor. Before the cap the file grew with every event.
func TestConnectionLogFileStaysUnderDefaultCap(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mesh", "connections.jsonl")
	log, err := NewConnectionLog(path, 5)
	if err != nil {
		t.Fatal(err)
	}
	reason := strings.Repeat("r", 4096)
	for i := 0; i < 3000; i++ { // about 12 MiB of lines
		log.Record(ConnectionEvent{Event: "disconnected", Reason: reason})
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() > 8<<20 {
		t.Fatalf("live file is %d bytes, over the 8 MiB default cap", info.Size())
	}
}
