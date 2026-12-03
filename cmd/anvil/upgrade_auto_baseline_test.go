package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRecognizedNodeRequiresRenderedIdentityAndSandbox(t *testing.T) {
	tests := []struct {
		name, body, reason string
	}{
		{"user", "User=nobody", "User"},
		{"group", "Group=other", "Group"},
		{"working directory", "WorkingDirectory=/tmp", "WorkingDirectory"},
		{"protect system", "ProtectSystem=full", "ProtectSystem"},
		{"protect home", "ProtectHome=no", "ProtectHome"},
		{"no new privileges", "NoNewPrivileges=no", "NoNewPrivileges"},
		{"private tmp", "PrivateTmp=no", "PrivateTmp"},
		{"read write paths", "ReadWritePaths=\nReadWritePaths=/tmp", "ReadWritePaths"},
		{"ambient capability", "AmbientCapabilities=CAP_SYS_ADMIN", "AmbientCapabilities"},
		{"bounding capability", "CapabilityBoundingSet=CAP_SYS_ADMIN", "CapabilityBoundingSet"},
		{"extra pre command", "ExecStartPre=/bin/true", "ExecStartPre"},
		{"post command", "ExecStartPost=/bin/true", "ExecStartPost"},
		{"dynamic user", "DynamicUser=yes", "DynamicUser"},
		{"supplementary groups", "SupplementaryGroups=wheel", "SupplementaryGroups"},
		{"extension directories", "ExtensionDirectories=/tmp", "ExtensionDirectories"},
		{"extra environment file", "EnvironmentFile=/tmp/extra.env", "EnvironmentFiles"},
		{"state directory", "StateDirectory=other", "StateDirectory"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			deps, _, _ := automaticTestDeps(t)
			deps = rootedSystemdDeps(t, deps)
			writeDropIn(t, deps.scope.Path, "etc/systemd/system/anvil-a.service.d", "changed.conf", "[Service]\n"+test.body+"\n")
			judgments, err := judgeNodeUnits(deps)
			if err != nil || len(judgments) != 1 || judgments[0].Reason != test.reason {
				t.Fatalf("judgments=%+v err=%v want reason %q", judgments, err, test.reason)
			}
		})
	}

	t.Run("main file cannot select another account", func(t *testing.T) {
		deps, _, _ := automaticTestDeps(t)
		path := filepath.Join(deps.paths.systemdDir, "anvil-a.service")
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		raw = []byte(strings.Replace(string(raw), "User=anvil", "User=nobody", 1))
		if err := os.WriteFile(path, raw, 0644); err != nil {
			t.Fatal(err)
		}
		deps.unitInfo = newFakeSystemd(deps.paths.systemdDir).unitInfo
		judgments, err := judgeNodeUnits(deps)
		if err != nil || len(judgments) != 1 || judgments[0].Reason != nodeReasonUnitFileValues {
			t.Fatalf("judgments=%+v err=%v", judgments, err)
		}
	})
}

func TestRecognizedNodeAcceptsOnlyStandardAndGatewayCapabilityShapes(t *testing.T) {
	for _, gateway := range []bool{false, true} {
		name := "standard"
		if gateway {
			name = "gateway"
		}
		t.Run(name, func(t *testing.T) {
			deps, _, _ := automaticTestDeps(t)
			if gateway {
				unit, err := renderGatewayUnit("a", deps.scope.Path, filepath.Join(deps.scope.Path, "data"), "/opt/anvil")
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(deps.paths.systemdDir, "anvil-a.service"), []byte(unit), 0644); err != nil {
					t.Fatal(err)
				}
				deps.unitInfo = newFakeSystemd(deps.paths.systemdDir).unitInfo
			}
			judgments, err := judgeNodeUnits(deps)
			if err != nil || len(judgments) != 1 || judgments[0].Reason != "" {
				t.Fatalf("judgments=%+v err=%v", judgments, err)
			}
		})
	}
}

func TestSchedulerRecognitionRejectsExtraServiceAuthority(t *testing.T) {
	tests := []struct{ name, body, property string }{
		{"user", "User=anvil", "User"},
		{"sandbox", "ProtectSystem=strict", "ProtectSystem"},
		{"bind mount", "BindPaths=/tmp", "BindPaths"},
		{"pre command", "ExecStartPre=/bin/true", "ExecStartPre"},
		{"post command", "ExecStartPost=/bin/true", "ExecStartPost"},
		{"capability", "AmbientCapabilities=CAP_NET_BIND_SERVICE", "AmbientCapabilities"},
		{"environment file", "EnvironmentFile=/tmp/extra.env", "EnvironmentFiles"},
		{"dynamic user", "DynamicUser=yes", "DynamicUser"},
		{"supplementary groups", "SupplementaryGroups=wheel", "SupplementaryGroups"},
		{"extension directories", "ExtensionDirectories=/tmp", "ExtensionDirectories"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			deps, _, _ := automaticTestDeps(t)
			deps = rootedSystemdDeps(t, deps)
			if err := os.WriteFile(filepath.Join(deps.paths.systemdDir, autoServiceName), []byte(renderAutoService()), 0644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(deps.paths.systemdDir, autoTimerName), []byte(renderAutoTimer()), 0644); err != nil {
				t.Fatal(err)
			}
			writeDropIn(t, deps.scope.Path, "etc/systemd/system/"+autoServiceName+".d", "authority.conf", "[Service]\n"+test.body+"\n")
			fake := newFakeSystemd(deps.paths.systemdDir)
			deps.unitInfo = fake.unitInfo
			service, _, err := inspectAutomaticUnits(deps)
			if err != nil || service.state != effectiveUnitDiffers || service.differs != test.property {
				t.Fatalf("service=%+v err=%v want %s", service, err, test.property)
			}
		})
	}
}

func TestSchedulerRecognitionAcceptsTightenedBooleanSandbox(t *testing.T) {
	for _, property := range []string{"ProtectHome", "PrivateTmp", "NoNewPrivileges"} {
		t.Run(property, func(t *testing.T) {
			deps, _, _ := automaticTestDeps(t)
			deps = rootedSystemdDeps(t, deps)
			if err := os.WriteFile(filepath.Join(deps.paths.systemdDir, autoServiceName), []byte(renderAutoService()), 0644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(deps.paths.systemdDir, autoTimerName), []byte(renderAutoTimer()), 0644); err != nil {
				t.Fatal(err)
			}
			writeDropIn(t, deps.scope.Path, "etc/systemd/system/"+autoServiceName+".d", "hardening.conf", "[Service]\n"+property+"=yes\n")
			deps.unitInfo = newFakeSystemd(deps.paths.systemdDir).unitInfo
			service, _, err := inspectAutomaticUnits(deps)
			if err != nil || service.state != effectiveUnitTrusted || service.differs != "" {
				t.Fatalf("service=%+v err=%v", service, err)
			}
		})
	}
}

func TestSchedulerRecognitionAcceptsNarrowedBoundingSet(t *testing.T) {
	deps, _, _ := automaticTestDeps(t)
	deps = rootedSystemdDeps(t, deps)
	if err := os.WriteFile(filepath.Join(deps.paths.systemdDir, autoServiceName), []byte(renderAutoService()), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(deps.paths.systemdDir, autoTimerName), []byte(renderAutoTimer()), 0644); err != nil {
		t.Fatal(err)
	}
	// A bounding set can only remove authority from the root scheduler.
	writeDropIn(t, deps.scope.Path, "etc/systemd/system/"+autoServiceName+".d", "hardening.conf", "[Service]\nCapabilityBoundingSet=CAP_SYS_ADMIN\n")
	deps.unitInfo = newFakeSystemd(deps.paths.systemdDir).unitInfo
	service, _, err := inspectAutomaticUnits(deps)
	if err != nil || service.state != effectiveUnitTrusted || service.differs != "" {
		t.Fatalf("service=%+v err=%v", service, err)
	}
}

func TestSchedulerWithoutBoundingSetRunsThroughFakeSystemd(t *testing.T) {
	deps, _, _ := automaticTestDeps(t)
	deps = rootedSystemdDeps(t, deps)
	service := strings.Replace(renderAutoService(), "CapabilityBoundingSet=\n", "", 1)
	if err := os.WriteFile(filepath.Join(deps.paths.systemdDir, autoServiceName), []byte(service), 0644); err != nil {
		t.Fatal(err)
	}
	fake := newFakeSystemd(deps.paths.systemdDir)
	deps.unitInfo = fake.unitInfo
	if _, err := enableAutomaticUpdates(defaultAutoUpdateDelay, deps); err != nil {
		t.Fatalf("auto on: %v", err)
	}
	status, err := automaticUpdateStatus(deps)
	if err != nil || status.Desired == nil || !status.Desired.Enabled {
		t.Fatalf("auto status=%+v err=%v", status, err)
	}
	if result := automaticPolicyRun(nil, deps); result.Result != "installed" {
		t.Fatalf("scheduled run=%+v", result)
	}
}

func TestEarlierRenderedNodeTemplatesAreUnrecognizedByFirstBaselineDifference(t *testing.T) {
	tests := []struct {
		name, reason string
		mutate       func(string) string
	}{
		{"v0.3.0-v2.1.0", "ExecStartPre", func(unit string) string {
			unit = strings.Replace(unit, "ExecStartPre=/opt/anvil/anvil doctor --locks-only\n", "", 1)
			return strings.Replace(unit, "PrivateTmp=true\n", "", 1)
		}},
		{"v2.2.0-v2.2.3", "ExecStartPre", func(unit string) string {
			unit = strings.Replace(unit, "doctor --locks-only", "doctor --fix-locks-only", 1)
			return strings.Replace(unit, "PrivateTmp=true\n", "", 1)
		}},
		{"v2.3.0-v3.0.0", "PrivateTmp", func(unit string) string {
			return strings.Replace(unit, "PrivateTmp=true\n", "", 1)
		}},
		{"v3.0.1-v3.8.0", "CapabilityBoundingSet", func(unit string) string {
			return strings.Replace(unit, gatewayCapabilityReset+"\n", "", 1)
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			deps, _, _ := automaticTestDeps(t)
			path := filepath.Join(deps.paths.systemdDir, "anvil-a.service")
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(test.mutate(string(raw))), 0644); err != nil {
				t.Fatal(err)
			}
			deps.unitInfo = newFakeSystemd(deps.paths.systemdDir).unitInfo
			judgments, err := judgeNodeUnits(deps)
			if err != nil || len(judgments) != 1 || judgments[0].Reason != test.reason {
				t.Fatalf("judgments=%+v err=%v want %s", judgments, err, test.reason)
			}
		})
	}
}
