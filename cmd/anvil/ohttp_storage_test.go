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

// A key directory that cannot be created (here a plain file stands where the
// directory belongs) turns OHTTP off; it does not stop the node from booting,
// and the log names neither the path nor the cause.
func TestUnavailableOHTTPKeyStorageDisablesGatewayWithoutStoppingBoot(t *testing.T) {
	dataDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dataDir, "ohttp"), []byte("not a directory\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{}
	cfg.Node.DataDir = dataDir
	cfg.OHTTP.Enabled = true
	cfg.OHTTP.PerMinute = 600
	cfg.OHTTP.KeyGraceMinutes = 1440

	var logs bytes.Buffer
	previousOutput, previousFlags := log.Writer(), log.Flags()
	log.SetOutput(&logs)
	log.SetFlags(0)
	t.Cleanup(func() {
		log.SetOutput(previousOutput)
		log.SetFlags(previousFlags)
	})
	gateway, err := (&nodeRuntime{cfg: cfg}).openOHTTP()
	if err != nil || gateway != nil {
		t.Fatalf("open with unavailable key storage = gateway %v, error %v; boot must continue", gateway, err)
	}
	if got := strings.TrimSpace(logs.String()); got != "OHTTP gateway disabled: key storage is unavailable" {
		t.Fatalf("startup log = %q", got)
	}
}
