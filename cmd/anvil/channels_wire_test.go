package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/config"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/wallet"
)

func TestChannelsStayUnwiredWhileDisabled(t *testing.T) {
	cfg, err := config.Parse(nil)
	if err != nil {
		t.Fatal(err)
	}
	service, err := (&nodeRuntime{cfg: cfg}).openChannels()
	if err != nil || service != nil {
		t.Fatalf("disabled channels = %v, %v", service, err)
	}
}

func TestEnabledChannelsRequireWalletAndFailClosedOnCorruptState(t *testing.T) {
	cfg, err := config.Parse([]byte("[channels]\nenabled=true\n"))
	if err != nil {
		t.Fatal(err)
	}
	cfg.Node.DataDir = t.TempDir()
	if _, err := (&nodeRuntime{cfg: cfg}).openChannels(); err == nil || !strings.Contains(err.Error(), "wallet") {
		t.Fatalf("enabled without wallet: %v", err)
	}
	key, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	w, err := wallet.NewCompletedProtoWallet(key)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(cfg.Node.DataDir, "channels")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, strings.Repeat("11", 32)+".json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := (&nodeRuntime{cfg: cfg, verifierWallet: w}).openChannels(); err == nil || !strings.Contains(err.Error(), "corrupt channel record") {
		t.Fatalf("corrupt channel state: %v", err)
	}
}
