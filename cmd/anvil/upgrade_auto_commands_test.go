package main

import (
	"encoding/json"
	"errors"
	"flag"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/updatepolicy"
)

func TestAutomaticUnitFilesGolden(t *testing.T) {
	wantService := `[Unit]
Description=Anvil automatic update
Wants=network-online.target time-sync.target
After=network-online.target time-sync.target

[Service]
Type=oneshot
ExecStart=/usr/local/bin/anvil upgrade auto run --policy=desired
TimeoutStartSec=infinity
`
	wantTimer := `[Timer]
OnCalendar=hourly
RandomizedDelaySec=55min
FixedRandomDelay=true
Persistent=true

[Install]
WantedBy=timers.target
`
	if got := renderAutoService(); got != wantService {
		t.Fatalf("service unit:\n%s\nwant:\n%s", got, wantService)
	}
	if got := renderAutoTimer(); got != wantTimer {
		t.Fatalf("timer unit:\n%s\nwant:\n%s", got, wantTimer)
	}
	for _, forbidden := range []string{"Restart=", "[Install]", "CapabilityBoundingSet", "AmbientCapabilities", "User=", "Group="} {
		if strings.Contains(wantService, forbidden) {
			t.Fatalf("service contains forbidden %q", forbidden)
		}
	}
}

func TestRenderedPolicyMarkerFailsClosedWithLegacyRunFlags(t *testing.T) {
	service := renderAutoService()
	wantLine := "ExecStart=/usr/local/bin/anvil upgrade auto run --policy=desired"
	var execLine string
	for _, line := range strings.Split(service, "\n") {
		if strings.HasPrefix(line, "ExecStart=") {
			execLine = line
		}
	}
	if execLine != wantLine {
		t.Fatalf("ExecStart=%q want=%q", execLine, wantLine)
	}
	legacy := flag.NewFlagSet("upgrade auto run", flag.ContinueOnError)
	legacy.SetOutput(io.Discard)
	legacy.Duration("delay", 24*time.Hour, "")
	fields := strings.Fields(strings.TrimPrefix(execLine, "ExecStart="))
	if len(fields) < 5 {
		t.Fatalf("rendered ExecStart fields=%v", fields)
	}
	if err := legacy.Parse(fields[4:]); err == nil {
		t.Fatal("legacy run flags accepted the desired-policy marker")
	}
}

func TestRunPolicyMarkerAcceptsOnlyDesired(t *testing.T) {
	for _, test := range []struct {
		value   string
		present bool
		valid   bool
	}{
		{"", false, true},
		{"desired", true, true},
		{"", true, false},
		{"legacy", true, false},
	} {
		err := validateAutoPolicyMarker(test.value, test.present)
		if (err == nil) != test.valid {
			t.Fatalf("value=%q present=%v err=%v", test.value, test.present, err)
		}
	}
}

func TestAutomaticRunReturnsFailureExitCodeWhenObservationFails(t *testing.T) {
	deps, _, now := automaticTestDeps(t)
	targets, _, _ := scanRootAutoServiceTargets(deps)
	writeTargetDesired(t, targets[0], updatepolicy.Desired{DelaySeconds: 1, Generation: 1, UpdatedAt: now.Unix()})
	blocker := filepath.Join(deps.scope.Path, "observed-parent-is-file")
	if err := os.WriteFile(blocker, []byte("block"), 0600); err != nil {
		t.Fatal(err)
	}
	deps.paths.observedPath = filepath.Join(blocker, "observed.json")
	result := automaticPolicyRun(nil, deps)
	if got := automaticRunExitCode(result); result.Result != "failed" || result.Message != "write observed state" || got != 1 {
		t.Fatalf("result=%+v exit code=%d", result, got)
	}
}

func TestAutomaticDelayBounds(t *testing.T) {
	for _, delay := range []time.Duration{0, maxAutoUpdateDelay} {
		if err := validateAutoDelay(delay); err != nil {
			t.Fatalf("delay %v rejected: %v", delay, err)
		}
	}
	for _, delay := range []time.Duration{-time.Second, maxAutoUpdateDelay + time.Second} {
		if err := validateAutoDelay(delay); err == nil {
			t.Fatalf("delay %v accepted", delay)
		}
	}
}

func TestAutoOnUpdatesDesiredStateAndKeepsUnitsEnabled(t *testing.T) {
	deps, _, now := automaticTestDeps(t)
	var calls []string
	deps.systemctl = func(args ...string) (string, error) {
		calls = append(calls, strings.Join(args, " "))
		return "", nil
	}
	if _, err := enableAutomaticUpdates(24*time.Hour, deps); err != nil {
		t.Fatal(err)
	}
	if _, err := enableAutomaticUpdates(48*time.Hour, deps); err != nil {
		t.Fatal(err)
	}
	candidates, _ := readAutomaticPolicies(deps)
	effective, ok := effectiveAutomaticPolicy(candidates)
	if !ok || !effective.Desired.Enabled || effective.Desired.DelaySeconds != int64(48*time.Hour/time.Second) || effective.Desired.Generation != 2 || effective.Desired.UpdatedAt != now.Unix() {
		t.Fatalf("effective=%+v ok=%v", effective, ok)
	}
	raw, err := os.ReadFile(filepath.Join(deps.paths.systemdDir, autoServiceName))
	if err != nil || strings.Contains(string(raw), "--delay") {
		t.Fatalf("service=%q err=%v", raw, err)
	}
	wantCalls := []string{
		"daemon-reload", "enable --now anvil_upgrade.timer",
		"daemon-reload", "enable --now anvil_upgrade.timer",
	}
	if !reflect.DeepEqual(calls, wantCalls) {
		t.Fatalf("systemctl calls=%v want=%v", calls, wantCalls)
	}
}

func TestAutoOnRecordsPolicyWithoutCompiledKeys(t *testing.T) {
	deps, _, _ := automaticTestDeps(t)
	deps.hasKeys = func() error { return errors.New("no trusted release keys") }
	if _, err := enableAutomaticUpdates(defaultAutoUpdateDelay, deps); err != nil {
		t.Fatal(err)
	}
	if candidates, _ := readAutomaticPolicies(deps); len(candidates) != 1 || !candidates[0].Desired.Enabled {
		t.Fatalf("candidates=%+v", candidates)
	}
}

func TestAutoOffWritesDisabledPolicyAndLeavesUnitsEnabled(t *testing.T) {
	deps, _, _ := automaticTestDeps(t)
	if _, err := enableAutomaticUpdates(defaultAutoUpdateDelay, deps); err != nil {
		t.Fatal(err)
	}
	var calls []string
	deps.systemctl = func(args ...string) (string, error) {
		calls = append(calls, strings.Join(args, " "))
		return "", nil
	}
	running, err := disableAutomaticUpdates(deps)
	if err != nil || running {
		t.Fatalf("running=%v err=%v", running, err)
	}
	for _, name := range []string{autoServiceName, autoTimerName} {
		if _, err := os.Stat(filepath.Join(deps.paths.systemdDir, name)); err != nil {
			t.Fatalf("%s missing: %v", name, err)
		}
	}
	candidates, _ := readAutomaticPolicies(deps)
	if len(candidates) != 1 || candidates[0].Desired.Enabled {
		t.Fatalf("candidates=%+v", candidates)
	}
	want := []string{"daemon-reload", "enable --now anvil_upgrade.timer"}
	if !reflect.DeepEqual(calls, want) {
		t.Fatalf("calls=%v want=%v", calls, want)
	}
}

func TestRootPolicyGenerationSaturatesAtExactJSONLimit(t *testing.T) {
	deps, _, now := automaticTestDeps(t)
	targets, _, _ := scanRootAutoServiceTargets(deps)
	writeTargetDesired(t, targets[0], updatepolicy.Desired{Enabled: true, DelaySeconds: 1, Generation: updatepolicy.MaxGeneration, UpdatedAt: now.Unix()})
	got, err := writePolicyToTargets(targets, false, time.Second, now.UTC(), deps.scope)
	if err != nil || got.Generation != updatepolicy.MaxGeneration || got.Enabled {
		t.Fatalf("desired=%+v err=%v", got, err)
	}
}

func TestAutomaticStatusReadsDesiredObservedAndTimerPresence(t *testing.T) {
	deps, _, now := automaticTestDeps(t)
	if err := os.MkdirAll(deps.paths.systemdDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(deps.paths.systemdDir, autoServiceName), []byte(renderAutoService()), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(deps.paths.systemdDir, autoTimerName), []byte(renderAutoTimer()), 0644); err != nil {
		t.Fatal(err)
	}
	// The timer counts as installed only when enabled, as `systemctl
	// enable` leaves it: linked from timers.target.wants.
	wants := filepath.Join(deps.paths.systemdDir, "timers.target.wants")
	if err := os.Mkdir(wants, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(deps.paths.systemdDir, autoTimerName), filepath.Join(wants, autoTimerName)); err != nil {
		t.Fatal(err)
	}
	targets, _, err := scanRootAutoServiceTargets(deps)
	if err != nil || len(targets) != 1 {
		t.Fatalf("targets=%v err=%v", targets, err)
	}
	desired := updatepolicy.Desired{Enabled: true, DelaySeconds: 36 * 3600, Generation: 3, UpdatedAt: now.Unix()}
	if err := deps.scope.WriteDesired(targets[0].DataDir, desired, targets[0].UID, targets[0].GID, deps.now()); err != nil {
		t.Fatal(err)
	}
	observed := updatepolicy.Observed{CheckedAt: now.Unix(), Effective: updatepolicy.Effective{Enabled: true, DelaySeconds: 36 * 3600, Generation: 3, SourceService: "anvil-a"}, PerService: map[string]string{"anvil-a": updatepolicy.ReasonValid}, Outcome: "waiting_delay", RunningVersion: deps.current, LatestVersion: "v3.7.1"}
	if err := deps.scope.WriteObserved(deps.paths.observedPath, observed); err != nil {
		t.Fatal(err)
	}
	status, err := automaticUpdateStatus(deps)
	if err != nil {
		t.Fatal(err)
	}
	if status.Desired == nil || !status.Desired.Enabled || status.Desired.DelaySeconds != 36*3600 || status.Observed == nil || status.Observed.Outcome != "waiting_delay" || !status.TimerInstalled || !status.EffectiveFromThisNode {
		t.Fatalf("status=%+v", status)
	}
}

func TestAutomaticStatusJSONContractAndNulls(t *testing.T) {
	deps, _, _ := automaticTestDeps(t)
	status, err := automaticUpdateStatus(deps)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(status)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	wantNames := []string{"desired", "desired_reason", "observed", "observed_reason", "effective_from_this_node", "timer_installed"}
	if len(fields) != len(wantNames) {
		t.Fatalf("JSON fields=%v", fields)
	}
	for _, name := range wantNames {
		if _, found := fields[name]; !found {
			t.Fatalf("missing JSON field %q", name)
		}
	}
	if fields["desired"] != nil || fields["observed"] != nil {
		t.Fatalf("status fields=%v", fields)
	}
}

func TestAutomaticStateAtomicPermissionsUnknownFieldsAndSkipLimit(t *testing.T) {
	root := t.TempDir()
	if err := os.Chmod(root, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "nested", "state.json")
	state := autoUpdateState{Version: autoStateVersion}
	for i := 0; i < 25; i++ {
		rememberSkipped(&state, "v3.7."+time.Unix(int64(i), 0).Format("05"), "test", time.Unix(int64(i), 0))
	}
	if err := writeAutoUpdateState(path, state, updatepolicy.RootScope{Path: root, UID: os.Geteuid()}); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0644 {
		t.Fatalf("file mode=%v err=%v", info.Mode().Perm(), err)
	}
	dirInfo, err := os.Stat(filepath.Dir(path))
	if err != nil || dirInfo.Mode().Perm() != 0755 {
		t.Fatalf("dir mode=%v err=%v", dirInfo.Mode().Perm(), err)
	}
	raw, _ := os.ReadFile(path)
	raw = append(raw[:len(raw)-2], []byte(",\n  \"future_field\": true\n}\n")...)
	if err := os.WriteFile(path, raw, 0644); err != nil {
		t.Fatal(err)
	}
	loaded, err := readAutoUpdateState(path)
	if err != nil || len(loaded.SkippedReleases) != 20 {
		t.Fatalf("loaded skips=%d err=%v", len(loaded.SkippedReleases), err)
	}
}

func TestAutomaticUnitNameIsOutsideEveryNodeUnitFilter(t *testing.T) {
	if strings.HasPrefix(autoServiceName, "anvil-") {
		t.Fatalf("automatic unit %q enters anvil-* filters", autoServiceName)
	}
	dir := t.TempDir()
	path := filepath.Join(dir, autoServiceName)
	original := "[Service]\nExecStart=/opt/anvil/anvil -config /missing/gateway.toml\n"
	if err := os.WriteFile(path, []byte(original), 0644); err != nil {
		t.Fatal(err)
	}
	if got := ensureExecStartPreHookIn(dir); got != 0 {
		t.Fatalf("ExecStartPre updater modified %d automatic units", got)
	}
	if got := ensureGatewayCapabilitiesIn(dir); got != 0 {
		t.Fatalf("gateway updater modified %d automatic units", got)
	}
	after, _ := os.ReadFile(path)
	if string(after) != original {
		t.Fatalf("automatic unit changed:\n%s", after)
	}
}

func TestDeployAutoUpdateFlagAndDryRunChoice(t *testing.T) {
	original := deployAutoUpdateConfigureLocked
	t.Cleanup(func() { deployAutoUpdateConfigureLocked = original })
	calls := 0
	var choices []bool
	deployAutoUpdateConfigureLocked = func(_ []deployPlan, enabled bool) error { calls++; choices = append(choices, enabled); return nil }
	configureDeployAutomaticUpdates(nil, false, true)
	configureDeployAutomaticUpdates(nil, true, true)
	if calls != 0 {
		t.Fatalf("dry-run calls=%d", calls)
	}
	configureDeployAutomaticUpdates(nil, false, false)
	configureDeployAutomaticUpdates(nil, true, false)
	if calls != 2 || !reflect.DeepEqual(choices, []bool{false, true}) {
		t.Fatalf("deploy calls=%d choices=%v", calls, choices)
	}
	source, err := os.ReadFile("deploy.go")
	if err != nil {
		t.Fatal(err)
	}
	optionsSource, err := os.ReadFile("deploy_options.go")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(optionsSource), `fs.BoolVar(&options.autoUpdate, "auto-update"`) ||
		!strings.Contains(string(source), "configureDeployAutomaticUpdates(allPlans, options.autoUpdate, true)") ||
		!strings.Contains(string(source), "configureDeployAutomaticUpdates(allPlans, options.autoUpdate, false)") {
		t.Fatal("deploy does not configure the always-installed timer in both modes")
	}
}

func TestManualAndAutomaticUpgradeLockExcludeEachOther(t *testing.T) {
	path := filepath.Join(t.TempDir(), "upgrade.lock")
	unlock, acquired, err := acquireUpgradeLock(path)
	if err != nil || !acquired {
		t.Fatalf("first lock acquired=%v err=%v", acquired, err)
	}
	defer unlock()
	secondUnlock, secondAcquired, err := acquireUpgradeLock(path)
	if err != nil || secondAcquired {
		t.Fatalf("second lock acquired=%v err=%v", secondAcquired, err)
	}
	secondUnlock()
	source, err := os.ReadFile("upgrade.go")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(source), "acquireUpgradeLock(productionAutoUpdatePaths.lockPath)") ||
		!strings.Contains(string(source), "another anvil upgrade is running; try again when it finishes") {
		t.Fatal("manual upgrade path does not acquire and report the shared lock")
	}
}
