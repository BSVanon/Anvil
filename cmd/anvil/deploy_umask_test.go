//go:build linux || darwin

package main

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestDeployFileModesUnderUmask(t *testing.T) {
	for _, tc := range []struct {
		name string
		mask int
	}{{"077", 0o077}, {"300", 0o300}, {"777", 0o777}} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			src := filepath.Join(root, "binary")
			if err := os.WriteFile(src, []byte("test binary"), 0600); err != nil {
				t.Fatal(err)
			}
			savedHost, savedLock, savedConfigure := deployHost, deployAcquireUpgradeLock, deployAutoUpdateConfigureLocked
			t.Cleanup(func() {
				deployHost, deployAcquireUpgradeLock, deployAutoUpdateConfigureLocked = savedHost, savedLock, savedConfigure
			})
			deployHost = deployHostOperations{
				assertRoot: func() {},
				ensureUser: func(string, bool) {},
				installBinary: func(_, dst string, _ []string) {
					if err := atomicCopyFile(src, dst, 0755); err != nil {
						t.Fatal(err)
					}
				},
				unitPath:       func(service string) string { return filepath.Join(root, service+".service") },
				chownRecursive: func(string, string) error { return nil },
				chown:          func(string, string) error { return nil },
				run:            func(string, ...string) error { return nil },
			}
			deployAcquireUpgradeLock = func(string) (func(), bool, error) { return func() {}, true, nil }
			deployAutoUpdateConfigureLocked = func([]deployPlan, bool) error { return nil }

			old := syscall.Umask(tc.mask)
			defer syscall.Umask(old)
			configDir := filepath.Join(root, "etc", "anvil")
			dataBase := filepath.Join(root, "var", "lib")
			installDir := filepath.Join(root, "opt", "anvil")
			options := parseDeployOptions([]string{
				"--config-dir", configDir, "--data-dir", dataBase, "--install-dir", installDir, "--skip-health",
			})
			code, stderr := runDeployStep(t, func() { deployWithOptions(options) })
			if code != -1 {
				t.Fatalf("deploy exited %d: %s", code, stderr)
			}

			dataDir := nodeDataDir(dataBase, "a")
			plan := deployPlan{dataDir: dataDir, sidecars: []byte(`[]`)}
			if err := installDeploySidecars(plan, false); err != nil {
				t.Fatal(err)
			}
			gatewayConfig := filepath.Join(configDir, "gateway.toml")
			writeGatewayConfigIfMissing(gatewayConfig, "a", dataDir, configDir, "node.example.invalid", "node", gatewayDeployArgs{}, false)
			modes := map[string]os.FileMode{
				filepath.Dir(configDir):                 0755,
				configDir:                               0755,
				filepath.Dir(dataBase):                  0755,
				dataBase:                                0755,
				filepath.Dir(installDir):                0755,
				installDir:                              0755,
				filepath.Join(installDir, "anvil"):      0755,
				filepath.Join(root, "anvil-a.service"):  0644,
				filepath.Join(configDir, "node-a.toml"): 0644,
				gatewayConfig:                           0644,
				filepath.Join(configDir, "node-a.env"):  0600,
				dataDir:                                 0700,
				filepath.Join(dataDir, "sidecars.json"): 0600,
			}
			for _, sub := range []string{"headers", "envelopes", "overlay", "wallet", "invoices", "proofs", "mesh"} {
				modes[filepath.Join(dataDir, sub)] = 0700
			}
			for path, want := range modes {
				info, err := os.Stat(path)
				if err != nil {
					t.Error(err)
				} else if got := info.Mode().Perm(); got != want {
					t.Errorf("%s mode = %04o, want %04o", path, got, want)
				}
			}
		})
	}
}
