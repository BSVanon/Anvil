package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestV390DoctorYesRecognizesUnitsLeftByV380Upgrade(t *testing.T) {
	tests := []struct {
		name     string
		template string
		gateway  bool
	}{
		{"v0.3.0-v2.1.0 standard", historicalUnitV030, false},
		{"v2.2.0-v2.2.3 standard", historicalUnitV220, false},
		{"v2.3.0-v3.0.0 standard", historicalUnitV230, false},
		{"v3.0.1-v3.8.0 standard", historicalUnitV380, false},
		{"v3.8.0 gateway", historicalGatewayUnitV380, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			deps := healthyDoctorAutoDeps(t)
			configDir := filepath.Join(deps.scope.Path, "config")
			dataDir := filepath.Join(deps.scope.Path, "data")
			if err := os.MkdirAll(configDir, 0755); err != nil {
				t.Fatal(err)
			}
			config := "[gateway]\nenabled = false\n"
			if test.gateway {
				config = "[gateway]\nenabled = true\n"
			}
			if err := os.WriteFile(filepath.Join(configDir, "node-a.toml"), []byte(config), 0644); err != nil {
				t.Fatal(err)
			}
			unit := renderHistoricalUnit(test.template, "/opt/anvil", configDir, dataDir)
			unitPath := filepath.Join(deps.paths.systemdDir, "anvil-a.service")
			if err := os.WriteFile(unitPath, []byte(unit), 0644); err != nil {
				t.Fatal(err)
			}

			// The old process performs its own historical hook rewrite before it
			// starts the newly installed binary's doctor --yes.
			ensureExecStartPreHookIn(deps.paths.systemdDir)
			fake := newFakeSystemd(deps.paths.systemdDir)
			deps.unitInfo = fake.unitInfo
			reloads := 0
			baseSystemctl := deps.systemctl
			deps.systemctl = func(args ...string) (string, error) {
				if len(args) == 1 && args[0] == "daemon-reload" {
					reloads++
					return "", nil
				}
				return baseSystemctl(args...)
			}

			for _, check := range doctorAutomaticUpdateRemediation(deps) {
				if !check.Healthy && !check.Notice {
					t.Fatalf("remediation failed: %+v", check)
				}
			}
			judgments, err := judgeNodeUnits(deps)
			if err != nil || len(judgments) != 1 || judgments[0].Reason != "" {
				t.Fatalf("judgments=%+v err=%v", judgments, err)
			}
			if reloads == 0 {
				t.Fatal("historical unit rewrites did not reload systemd")
			}
			raw, err := os.ReadFile(unitPath)
			if err != nil {
				t.Fatal(err)
			}
			text := string(raw)
			for _, line := range []string{
				"ExecStartPre=/opt/anvil/anvil doctor --locks-only",
				"CapabilityBoundingSet=",
				"PrivateTmp=true",
			} {
				if !unitHasExactLine(text, line) {
					t.Errorf("rewritten unit missing %q", line)
				}
			}
			if test.gateway && (!unitHasExactLine(text, gatewayCapabilityAmbient) || !unitHasExactLine(text, gatewayCapabilityBoundingSet)) {
				t.Errorf("gateway capabilities missing from rewritten unit")
			}
		})
	}
}

func TestV390DoctorYesMigratesV380SchedulerWithRealShapedSystemd(t *testing.T) {
	deps, _, _ := automaticTestDeps(t)
	deps.systemctl = enabledTimerSystemctl
	configDir := filepath.Join(deps.scope.Path, "config")
	dataDir := filepath.Join(deps.scope.Path, "data")
	if err := os.MkdirAll(configDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configDir, "node-a.toml"), []byte("[gateway]\nenabled = false\n"), 0644); err != nil {
		t.Fatal(err)
	}
	unit := renderHistoricalUnit(historicalUnitV380, "/opt/anvil", configDir, dataDir)
	if err := os.WriteFile(filepath.Join(deps.paths.systemdDir, "anvil-a.service"), []byte(unit), 0644); err != nil {
		t.Fatal(err)
	}
	writeLegacyAutomaticUnits(t, deps, 48*time.Hour)
	deps.unitInfo = newFakeSystemd(deps.paths.systemdDir).unitInfo
	for _, check := range doctorAutomaticUpdateRemediation(deps) {
		if !check.Healthy && !check.Notice {
			t.Fatalf("remediation failed: %+v", check)
		}
	}
	if judgments, err := judgeNodeUnits(deps); err != nil || len(judgments) != 1 || judgments[0].Reason != "" {
		t.Fatalf("judgments=%+v err=%v", judgments, err)
	}
}

func TestHistoricalUnitRewritesUseValidatedExecStartProgram(t *testing.T) {
	deps := healthyDoctorAutoDeps(t)
	configDir := filepath.Join(deps.scope.Path, "config")
	dataDir := filepath.Join(deps.scope.Path, "data")
	if err := os.MkdirAll(configDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configDir, "node-a.toml"), []byte("[gateway]\nenabled = false\n"), 0644); err != nil {
		t.Fatal(err)
	}
	unitPath := filepath.Join(deps.paths.systemdDir, "anvil-a.service")
	if err := os.WriteFile(unitPath, []byte(renderHistoricalUnit(historicalUnitV220, "/srv/anvil-current", configDir, dataDir)), 0644); err != nil {
		t.Fatal(err)
	}
	if ensureExecStartPreHookIn(deps.paths.systemdDir) != 1 || ensureGatewayCapabilitiesIn(deps.paths.systemdDir) != 1 {
		t.Fatal("custom install-dir unit was not rewritten")
	}
	raw, err := os.ReadFile(unitPath)
	if err != nil {
		t.Fatal(err)
	}
	if !unitHasExactLine(string(raw), "ExecStartPre=/srv/anvil-current/anvil doctor --locks-only") ||
		!unitHasExactLine(string(raw), gatewayCapabilityReset) {
		t.Fatalf("custom install-dir rewrite incomplete:\n%s", raw)
	}

	foreign := filepath.Join(deps.paths.systemdDir, "anvil-b.service")
	foreignText := strings.Replace(renderHistoricalUnit(historicalUnitV030, "/srv/anvil-current", configDir, dataDir),
		"ExecStart=/srv/anvil-current/anvil ", "ExecStart=relative/anvil ", 1)
	if err := os.WriteFile(foreign, []byte(foreignText), 0644); err != nil {
		t.Fatal(err)
	}
	if ensureExecStartPreHookIn(deps.paths.systemdDir) != 0 || ensureGatewayCapabilitiesIn(deps.paths.systemdDir) != 0 {
		t.Fatal("unit without an absolute anvil ExecStart was rewritten")
	}
}

func renderHistoricalUnit(template, installDir, configDir, dataDir string) string {
	return strings.NewReplacer(
		"{{INSTALL}}", installDir,
		"{{CONFIG}}", configDir,
		"{{DATA}}", dataDir,
	).Replace(template)
}

const historicalUnitV030 = `[Unit]
Description=Anvil Prime (seed node)
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
User=anvil
Group=anvil
WorkingDirectory={{INSTALL}}
ExecStart={{INSTALL}}/anvil -config {{CONFIG}}/node-a.toml
EnvironmentFile={{CONFIG}}/node-a.env
Restart=on-failure
RestartSec=5
LimitNOFILE=65536

# Security hardening
ProtectSystem=strict
ProtectHome=true
ReadWritePaths={{DATA}}
NoNewPrivileges=true

[Install]
WantedBy=multi-user.target
`

const historicalUnitV220 = `[Unit]
Description=Anvil Prime (seed node)
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
User=anvil
Group=anvil
WorkingDirectory={{INSTALL}}
# Pre-start self-heal: kill any orphan anvil processes that would hold
# LevelDB LOCK files and prevent this service instance from starting.
# Failure here must NOT block startup — runFixLocksOnly exits 0 even if
# the scan errors, so ExecStartPre never triggers a crash loop itself.
ExecStartPre={{INSTALL}}/anvil doctor --fix-locks-only
ExecStart={{INSTALL}}/anvil -config {{CONFIG}}/node-a.toml
EnvironmentFile={{CONFIG}}/node-a.env
Restart=on-failure
RestartSec=5
KillMode=control-group
KillSignal=SIGTERM
TimeoutStopSec=30
FinalKillSignal=SIGKILL
LimitNOFILE=65536

# Security hardening
ProtectSystem=strict
ProtectHome=true
ReadWritePaths={{DATA}}
NoNewPrivileges=true

[Install]
WantedBy=multi-user.target
`

const historicalUnitV230 = `[Unit]
Description=Anvil Prime (seed node)
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
User=anvil
Group=anvil
WorkingDirectory={{INSTALL}}
# Pre-start self-heal: kill any orphan anvil processes that would hold
# LevelDB LOCK files and prevent this service instance from starting.
# Failure here must NOT block startup — runLocksOnly exits 0 even if
# the scan errors, so ExecStartPre never triggers a crash loop itself.
ExecStartPre={{INSTALL}}/anvil doctor --locks-only
ExecStart={{INSTALL}}/anvil -config {{CONFIG}}/node-a.toml
EnvironmentFile={{CONFIG}}/node-a.env
Restart=on-failure
RestartSec=5
KillMode=control-group
KillSignal=SIGTERM
TimeoutStopSec=30
FinalKillSignal=SIGKILL
LimitNOFILE=65536

# Security hardening
ProtectSystem=strict
ProtectHome=true
ReadWritePaths={{DATA}}
NoNewPrivileges=true

[Install]
WantedBy=multi-user.target
`

const historicalUnitV380 = `[Unit]
Description=Anvil Prime (seed node)
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
User=anvil
Group=anvil
WorkingDirectory={{INSTALL}}
# Pre-start self-heal: kill any orphan anvil processes that would hold
# LevelDB LOCK files and prevent this service instance from starting.
# Failure here must NOT block startup — runLocksOnly exits 0 even if
# the scan errors, so ExecStartPre never triggers a crash loop itself.
ExecStartPre={{INSTALL}}/anvil doctor --locks-only
ExecStart={{INSTALL}}/anvil -config {{CONFIG}}/node-a.toml
EnvironmentFile={{CONFIG}}/node-a.env
Restart=on-failure
RestartSec=5
KillMode=control-group
KillSignal=SIGTERM
TimeoutStopSec=30
FinalKillSignal=SIGKILL
LimitNOFILE=65536

# Security hardening
ProtectSystem=strict
ProtectHome=true
ReadWritePaths={{DATA}}
NoNewPrivileges=true
# Private /tmp: wallet-toolbox's SQLite needs a writable temp dir for
# sort/temp-table ops on larger wallet DBs. Without this, ProtectSystem=strict
# makes /tmp read-only and SQLite returns "disk I/O error: permission denied"
# during CreateAction calls. Discovered in v3.0.0 production (anvil-a 443MB
# wallet); fix shipped in v3.0.1.
PrivateTmp=true

[Install]
WantedBy=multi-user.target
`

var historicalGatewayUnitV380 = func() string {
	unit := strings.Replace(historicalUnitV380, "LimitNOFILE=65536",
		fmt.Sprintf("LimitNOFILE=65536\n\n# Bind 80/443 without running as root.\n%s\n%s", gatewayCapabilityAmbient, gatewayCapabilityBoundingSet), 1)
	return unit
}()
