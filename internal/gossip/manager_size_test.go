package gossip

import (
	"bytes"
	"os"
	"testing"
)

func TestManagerFileStaysWithinLineTarget(t *testing.T) {
	raw, err := os.ReadFile("manager.go")
	if err != nil {
		t.Fatal(err)
	}
	if lines := bytes.Count(raw, []byte{'\n'}); lines > 400 {
		t.Fatalf("manager.go has %d lines, want at most 400", lines)
	}
}
