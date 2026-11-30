package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestAutomaticUnitFilesGolden(t *testing.T) {
	wantService := `[Unit]
Description=Anvil automatic update
Wants=network-online.target time-sync.target
After=network-online.target time-sync.target

[Service]
Type=oneshot
ExecStart=/usr/local/bin/anvil upgrade auto run --delay 24h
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
	if got := renderAutoService(24 * time.Hour); got != wantService {
		t.Fatalf("service unit:\n%s\nwant:\n%s", got, wantService)
	}
	if got := renderAutoTimer(); got != wantTimer {
		t.Fatalf("timer unit:\n%s\nwant:\n%s", got, wantTimer)
	}
	for _, forbidden := range []string{"Restart=", "[Install]"} {
		if strings.Contains(wantService, forbidden) {
			t.Fatalf("service contains forbidden %q", forbidden)
		}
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

func TestAutoOnUpdatesDelayClearsAttentionAndIsIdempotent(t *testing.T) {
	deps, _, now := automaticTestDeps(t)
	state := autoUpdateState{Version: autoStateVersion, NeedsAttention: &autoNeedsAttention{Reason: "repair me", At: formatAutoTime(*now)}}
	if err := writeAutoUpdateState(deps.paths.statePath, state, nil); err != nil {
		t.Fatal(err)
	}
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
	raw, err := os.ReadFile(filepath.Join(deps.paths.systemdDir, autoServiceName))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "--delay 48h") {
		t.Fatalf("updated service = %s", raw)
	}
	gotState, err := readAutoUpdateState(deps.paths.statePath)
	if err != nil || gotState.NeedsAttention != nil {
		t.Fatalf("state=%+v err=%v", gotState, err)
	}
	wantCalls := []string{
		"daemon-reload", "enable --now anvil_upgrade.timer",
		"daemon-reload", "enable --now anvil_upgrade.timer",
	}
	if !reflect.DeepEqual(calls, wantCalls) {
		t.Fatalf("systemctl calls=%v want=%v", calls, wantCalls)
	}
}

func TestAutoOnRefusesWithoutCompiledKeys(t *testing.T) {
	deps, _, _ := automaticTestDeps(t)
	deps.hasKeys = func() error { return errors.New("no trusted release keys") }
	if _, err := enableAutomaticUpdates(defaultAutoUpdateDelay, deps); err == nil || !strings.Contains(err.Error(), "compiled-in") {
		t.Fatalf("error=%v", err)
	}
	if _, err := os.Stat(filepath.Join(deps.paths.systemdDir, autoServiceName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unit unexpectedly written: %v", err)
	}
}

func TestAutoOffRemovesUnitsAndReportsRunningService(t *testing.T) {
	deps, _, _ := automaticTestDeps(t)
	if _, err := enableAutomaticUpdates(defaultAutoUpdateDelay, deps); err != nil {
		t.Fatal(err)
	}
	var calls []string
	deps.systemctl = func(args ...string) (string, error) {
		calls = append(calls, strings.Join(args, " "))
		if len(args) > 1 && args[0] == "is-active" && args[1] == autoServiceName {
			return "activating", nil
		}
		if len(args) > 0 && args[0] == "is-active" {
			return "inactive", errors.New("inactive")
		}
		if len(args) > 0 && args[0] == "is-enabled" {
			return "disabled", errors.New("disabled")
		}
		return "", nil
	}
	running, err := disableAutomaticUpdates(deps)
	if err != nil || !running {
		t.Fatalf("running=%v err=%v", running, err)
	}
	for _, name := range []string{autoServiceName, autoTimerName} {
		if _, err := os.Stat(filepath.Join(deps.paths.systemdDir, name)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s remains: %v", name, err)
		}
	}
	want := []string{"is-active anvil_upgrade.service", "disable --now anvil_upgrade.timer", "daemon-reload", "is-active anvil_upgrade.timer", "is-enabled anvil_upgrade.timer"}
	if !reflect.DeepEqual(calls, want) {
		t.Fatalf("calls=%v want=%v", calls, want)
	}
}

func TestAutomaticStatusReadsUnitsStateAndSystemd(t *testing.T) {
	deps, _, now := automaticTestDeps(t)
	if err := os.MkdirAll(deps.paths.systemdDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(deps.paths.systemdDir, autoServiceName), []byte(renderAutoService(36*time.Hour)), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(deps.paths.systemdDir, autoTimerName), []byte(renderAutoTimer()), 0644); err != nil {
		t.Fatal(err)
	}
	state := autoUpdateState{Version: autoStateVersion, LastRun: &autoLastRun{At: formatAutoTime(*now), Result: "waiting", Release: "v3.7.1", Message: "delay"}}
	if err := writeAutoUpdateState(deps.paths.statePath, state, nil); err != nil {
		t.Fatal(err)
	}
	deps.systemctl = func(args ...string) (string, error) {
		joined := strings.Join(args, " ")
		if strings.Contains(joined, "UnitFileState") {
			return "enabled", nil
		}
		if strings.Contains(joined, "NextElapseUSecRealtime") {
			return "2026-12-01T14:00:00Z", nil
		}
		return "", nil
	}
	status, err := automaticUpdateStatus(deps)
	if err != nil {
		t.Fatal(err)
	}
	if status.Enabled == nil || !*status.Enabled || status.DelaySeconds != 36*3600 || status.NextRun == nil || *status.NextRun != "2026-12-01T14:00:00Z" {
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
	wantNames := []string{"enabled", "delay_seconds", "current_version", "next_run", "last_run", "last_installed", "skipped_releases", "needs_attention", "installing", "state_error", "timer_error"}
	if len(fields) != len(wantNames) {
		t.Fatalf("JSON fields=%v", fields)
	}
	for _, name := range wantNames {
		if _, found := fields[name]; !found {
			t.Fatalf("missing JSON field %q", name)
		}
	}
	for _, name := range []string{"next_run", "last_run", "last_installed", "needs_attention", "installing", "state_error", "timer_error"} {
		if fields[name] != nil {
			t.Fatalf("%s=%v want null", name, fields[name])
		}
	}
	if skipped, ok := fields["skipped_releases"].([]any); !ok || len(skipped) != 0 {
		t.Fatalf("skipped_releases=%T %v", fields["skipped_releases"], fields["skipped_releases"])
	}
}

func TestAutomaticStateAtomicPermissionsUnknownFieldsAndSkipLimit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "state.json")
	state := autoUpdateState{Version: autoStateVersion}
	for i := 0; i < 25; i++ {
		rememberSkipped(&state, "v3.7."+time.Unix(int64(i), 0).Format("05"), "test", time.Unix(int64(i), 0))
	}
	if err := writeAutoUpdateState(path, state, nil); err != nil {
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
	original := deployAutoUpdateEnableLocked
	t.Cleanup(func() { deployAutoUpdateEnableLocked = original })
	calls := 0
	deployAutoUpdateEnableLocked = func() error { calls++; return nil }
	enableDeployAutoUpdate(false, false)
	enableDeployAutoUpdate(true, true)
	if calls != 0 {
		t.Fatalf("default-off/dry-run calls=%d", calls)
	}
	enableDeployAutoUpdate(true, false)
	if calls != 1 {
		t.Fatalf("enabled deploy calls=%d", calls)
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
		!strings.Contains(string(source), "enableDeployAutoUpdate(options.autoUpdate, true)") ||
		!strings.Contains(string(source), "enableDeployAutoUpdate(options.autoUpdate, false)") {
		t.Fatal("deploy does not wire --auto-update through dry-run and successful paths")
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
