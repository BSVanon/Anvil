package main

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/netguard"
	"github.com/BSVanon/Anvil/internal/netguard/nettest"
)

func writeCLINetworkUnit(t *testing.T, systemdDir, unit, netSection string) string {
	t.Helper()
	configPath := filepath.Join(systemdDir, unit+".toml")
	if err := os.WriteFile(configPath, []byte(netSection), 0600); err != nil {
		t.Fatal(err)
	}
	service := fmt.Sprintf("[Service]\nExecStart=/opt/anvil/anvil -config %s\n", configPath)
	if err := os.WriteFile(filepath.Join(systemdDir, unit+".service"), []byte(service), 0644); err != nil {
		t.Fatal(err)
	}
	return configPath
}

func TestCLINetworkConfigurationUsesExplicitOrStrictestInstalledConfig(t *testing.T) {
	t.Run("strictest installed mode", func(t *testing.T) {
		netguard.ResetForTest(t)
		dir := t.TempDir()
		writeCLINetworkUnit(t, dir, "anvil-a", "[net]\nproxy_mode='off'\n")
		writeCLINetworkUnit(t, dir, "anvil-b", "[net]\nproxy='socks5h://127.0.0.1:9050'\nproxy_mode='all'\n")
		writeCLINetworkUnit(t, dir, "anvil-c", "[net]\nproxy='socks5h://127.0.0.1:9051'\nproxy_mode='onion'\n")
		if err := configureNetworkForCLIIn("", dir); err != nil {
			t.Fatal(err)
		}
		settings := netguard.Default().Settings()
		if settings.Mode != "all" || settings.Proxy != "127.0.0.1:9050" {
			t.Fatalf("settings = %+v, want the all-mode unit", settings)
		}
	})

	t.Run("explicit config wins", func(t *testing.T) {
		netguard.ResetForTest(t)
		dir := t.TempDir()
		writeCLINetworkUnit(t, dir, "anvil-a", "[net]\nproxy='socks5h://127.0.0.1:9050'\nproxy_mode='all'\n")
		explicit := filepath.Join(dir, "chosen.toml")
		if err := os.WriteFile(explicit, []byte("[net]\nproxy_mode='off'\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := configureNetworkForCLIIn(explicit, dir); err != nil {
			t.Fatal(err)
		}
		if mode := netguard.Default().Settings().Mode; mode != "off" {
			t.Fatalf("mode = %s, want explicit off", mode)
		}
	})

	t.Run("no installed config uses defaults", func(t *testing.T) {
		netguard.ResetForTest(t)
		if err := configureNetworkForCLIIn("", t.TempDir()); err != nil {
			t.Fatal(err)
		}
		if mode := netguard.Default().Settings().Mode; mode != "off" {
			t.Fatalf("mode = %s, want compiled default off", mode)
		}
	})
}

func TestCLINetworkConfigurationFailsClosedOnUnreadableUnitConfig(t *testing.T) {
	netguard.ResetForTest(t)
	dir := t.TempDir()
	missing := filepath.Join(dir, "missing.toml")
	service := fmt.Sprintf("[Service]\nExecStart=/opt/anvil/anvil -config %s\n", missing)
	if err := os.WriteFile(filepath.Join(dir, "anvil-b.service"), []byte(service), 0644); err != nil {
		t.Fatal(err)
	}
	err := configureNetworkForCLIIn("", dir)
	if err == nil || !strings.Contains(err.Error(), "anvil-b.service") || !strings.Contains(err.Error(), "pass --config") {
		t.Fatalf("error = %v, want unit name and --config guidance", err)
	}
}

func TestCLINetworkConfigurationFailsClosedOnUnknownInstalledUnit(t *testing.T) {
	for _, tc := range []struct{ name, service string }{
		{"missing config", "ExecStart=/opt/anvil/anvil serve"},
		{"unparseable config", `ExecStart=/opt/anvil/anvil -config "/etc/anvil/a.toml"`},
		{"wrapper", "ExecStart=/usr/local/bin/start-anvil"},
		{"env", "ExecStart=/usr/bin/env anvil -config /etc/anvil/a.toml"},
		{"argument mentions anvil", "ExecStart=/usr/bin/lego --label=AnViL"},
		{"continuation mentions anvil", "ExecStart=/usr/bin/lego \\\n  --label=ANVIL"},
		{"runs as anvil", "User = anvil\nExecStart=/usr/bin/lego renew"},
		{"two starts", "ExecStart=/usr/bin/lego renew\nExecStart=/usr/bin/lego revoke"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "anvil-a.service"), []byte("[Service]\n"+tc.service+"\n"), 0644); err != nil {
				t.Fatal(err)
			}
			err := configureNetworkForCLIIn("", dir)
			const want = "anvil-a.service: config path cannot be determined; pass --config"
			if err == nil || err.Error() != want {
				t.Fatalf("error = %v, want %q", err, want)
			}
		})
	}
}

func TestCLINetworkConfigurationFailsClosedOnUnreadableUnitFile(t *testing.T) {
	dir := t.TempDir()
	if err := os.Symlink(filepath.Join(dir, "missing"), filepath.Join(dir, "anvil-a.service")); err != nil {
		t.Fatal(err)
	}
	err := configureNetworkForCLIIn("", dir)
	if err == nil || !strings.Contains(err.Error(), "anvil-a.service: unit file cannot be read; pass --config") {
		t.Fatalf("error = %v, want unreadable unit file and --config guidance", err)
	}
}

func TestCLINetworkConfigurationFailsClosedOnUnreadableDropIn(t *testing.T) {
	dir := t.TempDir()
	unitPath := filepath.Join(dir, "anvil-a.service")
	if err := os.WriteFile(unitPath, []byte(legoUnit), 0644); err != nil {
		t.Fatal(err)
	}
	dropInDir := unitPath + ".d"
	if err := os.Mkdir(dropInDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(dir, "missing"), filepath.Join(dropInDir, "10-start.conf")); err != nil {
		t.Fatal(err)
	}
	err := configureNetworkForCLIIn("", dir)
	if err == nil || !strings.Contains(err.Error(), "anvil-a.service: unit file cannot be read; pass --config") {
		t.Fatalf("error = %v, want unreadable unit file and --config guidance", err)
	}
}

func TestCLINetworkConfigurationFailsClosedOnUnreadableOverlay(t *testing.T) {
	netguard.ResetForTest(t)
	dir := t.TempDir()
	configPath := filepath.Join(dir, "node.toml")
	if err := os.WriteFile(configPath, []byte(fmt.Sprintf("[node]\ndata_dir = %q\n", dir)), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "settings.toml"), []byte("[net]\nproxy_mode = 'all'\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "anvil-a.service"), []byte(fmt.Sprintf("[Service]\nExecStart=/opt/anvil/anvil -config %s\n", configPath)), 0644); err != nil {
		t.Fatal(err)
	}
	strictLoader := func(path string) (*config.Config, error) {
		return config.LoadStrictOverlayWithReader(path, func(string) ([]byte, error) { return nil, os.ErrPermission })
	}
	err := configureNetworkForCLIInWithLoader("", dir, strictLoader)
	if err == nil || !strings.Contains(err.Error(), "anvil-a.service") || !strings.Contains(err.Error(), configPath) || !strings.Contains(err.Error(), "sudo") || !strings.Contains(err.Error(), "--config") {
		t.Fatalf("error = %v, want unit, config, sudo, and --config guidance", err)
	}
	err = configureNetworkForCLIInWithLoader(configPath, dir, strictLoader)
	if err == nil || !strings.Contains(err.Error(), configPath) || !strings.Contains(err.Error(), "sudo") || !strings.Contains(err.Error(), "--config") {
		t.Fatalf("explicit error = %v, want config, sudo, and --config guidance", err)
	}
}

func TestCLINetworkConfigurationPrintsInvalidOverlayWarning(t *testing.T) {
	netguard.ResetForTest(t)
	dir := t.TempDir()
	configPath := filepath.Join(dir, "node.toml")
	if err := os.WriteFile(configPath, []byte(fmt.Sprintf("[node]\ndata_dir = %q\n[net]\nproxy_mode = 'off'\n", dir)), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "settings.toml"), []byte("[net]\nproxy_mode = 'invalid'\n"), 0600); err != nil {
		t.Fatal(err)
	}
	read, write, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	original := os.Stderr
	os.Stderr = write
	err = configureNetworkForCLIIn(configPath, dir)
	_ = write.Close()
	os.Stderr = original
	output, readErr := io.ReadAll(read)
	_ = read.Close()
	if err != nil || readErr != nil {
		t.Fatalf("configure error = %v, read error = %v", err, readErr)
	}
	if !strings.Contains(string(output), "ignored invalid settings.toml") {
		t.Fatalf("warnings = %q, want invalid overlay warning", output)
	}
}

func TestNoFlagUpgradeDiscoveryUsesInstalledAllMode(t *testing.T) {
	proxy := nettest.UseAllMode(t, nil)
	proxyURL := "socks5h://" + netguard.Default().Settings().Proxy
	netguard.ResetForTest(t)
	dir := t.TempDir()
	writeCLINetworkUnit(t, dir, "anvil-a", "[net]\nproxy='"+proxyURL+"'\nproxy_mode='all'\n")
	if err := os.WriteFile(filepath.Join(dir, "anvil-label-cert.service"), []byte(legoUnit), 0644); err != nil {
		t.Fatal(err)
	}
	oldSystemdDir := cliSystemdDir
	cliSystemdDir = dir
	t.Cleanup(func() { cliSystemdDir = oldSystemdDir })
	oldExit := commandExit
	commandExit = func(int) { panic("test command exit") }
	t.Cleanup(func() { commandExit = oldExit })
	defer func() {
		if recovered := recover(); recovered != "test command exit" {
			t.Fatalf("cmdUpgrade panic = %v, want command exit", recovered)
		}
		if !proxy.Saw("api.github.com:443") {
			t.Fatalf("hosted discovery bypassed the proxy; saw %v", proxy.Seen())
		}
	}()
	cmdUpgrade(nil)
}
