//go:build linux || darwin

package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/config/settings"
	"golang.org/x/sys/unix"
)

func TestRootDiscoveryOverlaySafeRead(t *testing.T) {
	load := func(t *testing.T, prepare func(string, string)) (*config.Config, string, error) {
		t.Helper()
		target, scope := rootConfigFixture(t, "")
		prepare(filepath.Join(target.DataDir, settings.OverlayFileName), filepath.Dir(target.DataDir))
		return loadRootUpgradeConfiguration(target, scope)
	}
	assertRefused := func(t *testing.T, cfg *config.Config, status string, err error) {
		t.Helper()
		if err != nil || status != upgradeDiscoveryConfigInvalidDefaulted {
			t.Fatalf("status=%q err=%v", status, err)
		}
		if cfg.Upgrade.Discovery != config.UpgradeDiscoveryHostedThenChain {
			t.Fatalf("discovery=%q, want default source order", cfg.Upgrade.Discovery)
		}
	}

	t.Run("symlink target outside data directory is not read", func(t *testing.T) {
		target, scope := rootConfigFixture(t, "[upgrade]\ndiscovery = \"hosted\"\n")
		outside := filepath.Join(filepath.Dir(target.DataDir), "outside.toml")
		if err := os.WriteFile(outside, []byte("[upgrade]\ndiscovery = \"chain\"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, filepath.Join(target.DataDir, settings.OverlayFileName)); err != nil {
			t.Fatal(err)
		}
		cfg, status, err := loadRootUpgradeConfiguration(target, scope)
		if err != nil || status != upgradeDiscoveryConfigInvalidDefaulted || cfg.Upgrade.Discovery != config.UpgradeDiscoveryHosted {
			t.Fatalf("upgrade=%+v status=%q err=%v", cfg.Upgrade, status, err)
		}
	})

	t.Run("fifo is refused without blocking", func(t *testing.T) {
		target, scope := rootConfigFixture(t, "")
		path := filepath.Join(target.DataDir, settings.OverlayFileName)
		if err := unix.Mkfifo(path, 0600); err != nil {
			t.Fatal(err)
		}
		type result struct {
			cfg    *config.Config
			status string
			err    error
		}
		done := make(chan result, 1)
		go func() {
			cfg, status, err := loadRootUpgradeConfiguration(target, scope)
			done <- result{cfg: cfg, status: status, err: err}
		}()
		select {
		case got := <-done:
			assertRefused(t, got.cfg, got.status, got.err)
		case <-time.After(time.Second):
			t.Fatal("root overlay read blocked on a FIFO")
		}
	})

	t.Run("oversize file is refused", func(t *testing.T) {
		cfg, status, err := load(t, func(path, _ string) {
			if writeErr := os.WriteFile(path, make([]byte, maxRootSettingsOverlayBytes+1), 0600); writeErr != nil {
				t.Fatal(writeErr)
			}
		})
		assertRefused(t, cfg, status, err)
	})

	t.Run("directory is refused", func(t *testing.T) {
		cfg, status, err := load(t, func(path, _ string) {
			if mkdirErr := os.Mkdir(path, 0700); mkdirErr != nil {
				t.Fatal(mkdirErr)
			}
		})
		assertRefused(t, cfg, status, err)
	})

	t.Run("valid regular file is used", func(t *testing.T) {
		cfg, status, err := load(t, func(path, _ string) {
			if writeErr := os.WriteFile(path, []byte("[upgrade]\ndiscovery = \"chain\"\n"), 0640); writeErr != nil {
				t.Fatal(writeErr)
			}
		})
		if err != nil || status != upgradeDiscoveryConfigValid || cfg.Upgrade.Discovery != config.UpgradeDiscoveryChain {
			t.Fatalf("upgrade=%+v data_dir=%q status=%q warnings=%v err=%v", cfg.Upgrade, cfg.Node.DataDir, status, cfg.Warnings, err)
		}
	})
}

func TestRootDiscoveryMalformedLayeredOverlayUsesDefaultOrder(t *testing.T) {
	target, scope := rootConfigFixture(t, "")
	overlay := filepath.Join(target.DataDir, settings.OverlayFileName)
	if err := os.WriteFile(overlay, []byte("[upgrade]\ndiscovery = \"bogus\"\n"), 0640); err != nil {
		t.Fatal(err)
	}
	cfg, status, err := loadRootUpgradeConfiguration(target, scope)
	if err != nil || status != upgradeDiscoveryConfigInvalidDefaulted || cfg.Upgrade.Discovery != config.UpgradeDiscoveryHostedThenChain {
		t.Fatalf("upgrade=%+v status=%q err=%v", cfg.Upgrade, status, err)
	}
}
