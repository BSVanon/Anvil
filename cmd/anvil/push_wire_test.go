package main

import (
	"bytes"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/config"
)

func pushRuntime(t *testing.T) (*nodeRuntime, string) {
	t.Helper()
	dir := t.TempDir()
	cfg := &config.Config{}
	cfg.Node.DataDir = dir
	cfg.Push = config.PushConfig{Enabled: true, CoalesceSeconds: 30, MaxDevicesPerOwner: 10, MaxSubscriptions: 100}
	return &nodeRuntime{cfg: cfg}, dir
}

func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev, flags := log.Writer(), log.Flags()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(prev); log.SetFlags(flags) })
	return &buf
}

// A push store that cannot be opened or created turns push off with one log
// line; it never takes the node down.
func TestOpenPushRunsWithPushOffWhenTheStoreCannotBeOpened(t *testing.T) {
	t.Run("the push directory is a file", func(t *testing.T) {
		rt, dir := pushRuntime(t)
		if err := os.WriteFile(filepath.Join(dir, "push"), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		logs := captureLog(t)
		if hub := rt.openPush(); hub != nil {
			t.Fatal("openPush returned a hub for an unusable store")
		}
		if n := strings.Count(strings.TrimSpace(logs.String()), "\n") + 1; n != 1 || !strings.Contains(logs.String(), "web push is off") {
			t.Fatalf("log = %q, want one line saying push is off", logs.String())
		}
	})
	t.Run("the node key file is unreadable", func(t *testing.T) {
		rt, dir := pushRuntime(t)
		if err := os.MkdirAll(filepath.Join(dir, "push"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "push", "vapid.key"), []byte("not a key"), 0o600); err != nil {
			t.Fatal(err)
		}
		logs := captureLog(t)
		if hub := rt.openPush(); hub != nil {
			t.Fatal("openPush returned a hub for an unreadable key")
		}
		if !strings.Contains(logs.String(), "web push is off") || strings.Contains(logs.String(), "not a key") {
			t.Fatalf("log = %q", logs.String())
		}
	})
	t.Run("a usable store starts a hub", func(t *testing.T) {
		rt, _ := pushRuntime(t)
		hub := rt.openPush()
		if hub == nil {
			t.Fatal("openPush returned no hub for a usable store")
		}
		_ = hub.Close()
	})
}
