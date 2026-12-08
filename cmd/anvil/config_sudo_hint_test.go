//go:build unix

package main

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type exitSignal struct{ code int }

// runCaptured runs fn with os.Stderr captured and commandExit turned into a
// panic, and returns what was written and the exit code (-1 if none).
func runCaptured(t *testing.T, fn func()) (stderr string, code int) {
	t.Helper()
	originalExit, originalStderr := commandExit, os.Stderr
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stderr = writer
	commandExit = func(code int) { panic(exitSignal{code}) }
	code = -1
	func() {
		defer func() {
			if recovered := recover(); recovered != nil {
				signal, ok := recovered.(exitSignal)
				if !ok {
					panic(recovered)
				}
				code = signal.code
			}
		}()
		fn()
	}()
	_ = writer.Close()
	os.Stderr, commandExit = originalStderr, originalExit
	out, _ := io.ReadAll(reader)
	return string(out), code
}

// `anvil config get section.key`, with valid arguments, against an owner-only
// data directory run by a plain account: it fails, and says to use sudo.
func TestConfigGetOnAnOwnerOnlyDataDirectoryTellsAPlainAccountToUseSudo(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("a root test process can read a mode 000 directory")
	}
	dataDir := filepath.Join(t.TempDir(), "data")
	if err := os.Mkdir(dataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "node-a.toml")
	if err := os.WriteFile(path, []byte("[node]\nname = \"n\"\ndata_dir = \""+dataDir+"\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dataDir, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dataDir, 0o700) })

	stderr, code := runCaptured(t, func() { cmdConfig([]string{"get", "-config", path, "content.serve"}) })
	if code != 1 || !strings.Contains(stderr, "sudo") || strings.Count(stderr, "sudo") != 1 {
		t.Fatalf("exit %d, stderr %q; want exit 1 and one sudo hint", code, stderr)
	}
}
