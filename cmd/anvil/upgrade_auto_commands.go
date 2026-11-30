package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	autoServiceName = "anvil_upgrade.service"
	autoTimerName   = "anvil_upgrade.timer"
)

var serviceDelayPattern = regexp.MustCompile(`(?m)^ExecStart=/usr/local/bin/anvil upgrade auto run --delay ([^\s]+)$`)

var autoUpdateDepsProvider = productionAutoUpdateDeps

func cmdUpgradeAuto(args []string) {
	if len(args) == 0 {
		fatal("usage: anvil upgrade auto on|off|status|run")
	}
	deps := autoUpdateDepsProvider()
	switch args[0] {
	case "on":
		fs := flag.NewFlagSet("upgrade auto on", flag.ExitOnError)
		delay := fs.Duration("delay", defaultAutoUpdateDelay, "minimum release age before installation")
		_ = fs.Parse(args[1:])
		if err := validateAutoDelay(*delay); err != nil {
			fatal(err.Error())
		}
		assertRoot()
		enabled, err := enableAutomaticUpdates(*delay, deps)
		if err != nil {
			fatal(err.Error())
		}
		if enabled.QuarantinedState != "" {
			fmt.Printf("WARNING: moved corrupt automatic-update state to %s and created fresh state.\n", enabled.QuarantinedState)
		}
		if enabled.ClearedInstalling != "" {
			fmt.Printf("Cleared interrupted upgrade marker for %s.\n", enabled.ClearedInstalling)
		}
		fmt.Printf("Automatic updates enabled with a %s release delay.\n", formatAutoDelay(*delay))
	case "off":
		fs := flag.NewFlagSet("upgrade auto off", flag.ExitOnError)
		_ = fs.Parse(args[1:])
		assertRoot()
		running, err := disableAutomaticUpdates(deps)
		if err != nil {
			fatal(err.Error())
		}
		fmt.Println("Automatic updates disabled.")
		if running {
			fmt.Println("An automatic upgrade already in progress will finish.")
		}
	case "status":
		fs := flag.NewFlagSet("upgrade auto status", flag.ExitOnError)
		asJSON := fs.Bool("json", false, "print machine-readable status")
		_ = fs.Parse(args[1:])
		status, err := automaticUpdateStatus(deps)
		if err != nil {
			fatal(err.Error())
		}
		printAutomaticUpdateStatus(status, *asJSON)
	case "run":
		fs := flag.NewFlagSet("upgrade auto run", flag.ExitOnError)
		delay := fs.Duration("delay", defaultAutoUpdateDelay, "minimum release age before installation")
		_ = fs.Parse(args[1:])
		if err := validateAutoDelay(*delay); err != nil {
			fatal(err.Error())
		}
		assertRoot()
		result := runAutomaticUpdate(*delay, deps)
		fmt.Println(autoRunSummary(result))
		if result.Result == "failed" || result.Result == "needs_attention" {
			os.Exit(1)
		}
	default:
		fatal("usage: anvil upgrade auto on|off|status|run")
	}
}

func validateAutoDelay(delay time.Duration) error {
	if delay < 0 || delay > maxAutoUpdateDelay {
		return fmt.Errorf("--delay must be between 0 and %s", formatAutoDelay(maxAutoUpdateDelay))
	}
	return nil
}

func formatAutoDelay(delay time.Duration) string {
	if delay%time.Hour == 0 {
		return strconv.FormatInt(int64(delay/time.Hour), 10) + "h"
	}
	return delay.String()
}

func renderAutoService(delay time.Duration) string {
	return "[Unit]\n" +
		"Description=Anvil automatic update\n" +
		"Wants=network-online.target time-sync.target\n" +
		"After=network-online.target time-sync.target\n\n" +
		"[Service]\n" +
		"Type=oneshot\n" +
		"ExecStart=/usr/local/bin/anvil upgrade auto run --delay " + formatAutoDelay(delay) + "\n" +
		"TimeoutStartSec=infinity\n"
}

func renderAutoTimer() string {
	return "[Timer]\n" +
		"OnCalendar=hourly\n" +
		"RandomizedDelaySec=55min\n" +
		"FixedRandomDelay=true\n" +
		"Persistent=true\n\n" +
		"[Install]\n" +
		"WantedBy=timers.target\n"
}

type autoEnableResult struct {
	ClearedInstalling string
	QuarantinedState  string
}

func enableAutomaticUpdates(delay time.Duration, deps autoUpdateDeps) (autoEnableResult, error) {
	unlock, acquired, err := deps.lock(deps.paths.lockPath)
	if err != nil {
		return autoEnableResult{}, fmt.Errorf("take upgrade lock: %w", err)
	}
	if !acquired {
		return autoEnableResult{}, errors.New("an upgrade is running; run this again when it finishes")
	}
	defer unlock()
	return enableAutomaticUpdatesLocked(delay, deps)
}

func enableAutomaticUpdatesLocked(delay time.Duration, deps autoUpdateDeps) (autoEnableResult, error) {
	result := autoEnableResult{}
	if err := validateAutoDelay(delay); err != nil {
		return result, err
	}
	if err := deps.hasKeys(); err != nil {
		return result, fmt.Errorf("automatic updates require a compiled-in trusted release key: %w", err)
	}
	state, err := readAutoUpdateState(deps.paths.statePath)
	if err != nil {
		quarantine := deps.paths.statePath + ".corrupt-" + deps.now().UTC().Format("20060102T150405Z")
		if renameErr := os.Rename(deps.paths.statePath, quarantine); renameErr != nil {
			return result, fmt.Errorf("quarantine corrupt automatic-update state %s as %s: %w", deps.paths.statePath, quarantine, renameErr)
		}
		result.QuarantinedState = quarantine
		state = autoUpdateState{Version: autoStateVersion, SkippedReleases: []autoSkippedRelease{}}
	}
	if state.Installing != nil {
		result.ClearedInstalling = state.Installing.Release
	}
	state.NeedsAttention = nil
	state.Installing = nil
	if err := writeAutoState(deps, state); err != nil {
		return result, err
	}
	if err := writeAutoUnit(filepath.Join(deps.paths.systemdDir, autoServiceName), renderAutoService(delay), deps.owner); err != nil {
		return result, err
	}
	if err := writeAutoUnit(filepath.Join(deps.paths.systemdDir, autoTimerName), renderAutoTimer(), deps.owner); err != nil {
		return result, err
	}
	if _, err := deps.systemctl("daemon-reload"); err != nil {
		return result, fmt.Errorf("systemctl daemon-reload: %w", err)
	}
	if _, err := deps.systemctl("enable", "--now", autoTimerName); err != nil {
		return result, fmt.Errorf("enable automatic-update timer: %w", err)
	}
	return result, nil
}

func disableAutomaticUpdates(deps autoUpdateDeps) (bool, error) {
	active, _ := deps.systemctl("is-active", autoServiceName)
	disableOutput, disableErr := deps.systemctl("disable", "--now", autoTimerName)
	if disableErr != nil && !isMissingSystemdUnit(disableOutput, autoTimerName) {
		return false, fmt.Errorf("disable automatic-update timer: %s: %w", strings.TrimSpace(disableOutput), disableErr)
	}
	var removeFailures []string
	for _, name := range []string{autoServiceName, autoTimerName} {
		if err := os.Remove(filepath.Join(deps.paths.systemdDir, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			removeFailures = append(removeFailures, fmt.Sprintf("%s: %v", name, err))
		}
	}
	if _, err := deps.systemctl("daemon-reload"); err != nil {
		return false, fmt.Errorf("systemctl daemon-reload: %w", err)
	}
	if len(removeFailures) > 0 {
		return false, partialAutoRemovalError(deps, strings.Join(removeFailures, "; "))
	}
	timerActive, activeErr := deps.systemctl("is-active", autoTimerName)
	if activeErr == nil && strings.TrimSpace(timerActive) != "inactive" {
		return false, fmt.Errorf("automatic-update timer is still active (%s)", strings.TrimSpace(timerActive))
	}
	if activeErr != nil && !isInactiveSystemdUnit(timerActive, autoTimerName) {
		return false, fmt.Errorf("confirm automatic-update timer is inactive: %s: %w", strings.TrimSpace(timerActive), activeErr)
	}
	timerEnabled, enabledErr := deps.systemctl("is-enabled", autoTimerName)
	if enabledErr == nil && strings.TrimSpace(timerEnabled) != "disabled" {
		return false, fmt.Errorf("automatic-update timer is still enabled (%s)", strings.TrimSpace(timerEnabled))
	}
	if enabledErr != nil && !isDisabledSystemdUnit(timerEnabled, autoTimerName) {
		return false, fmt.Errorf("confirm automatic-update timer is disabled: %s: %w", strings.TrimSpace(timerEnabled), enabledErr)
	}
	return strings.TrimSpace(active) == "active" || strings.TrimSpace(active) == "activating", nil
}

// isMissingSystemdUnit recognizes each systemd's answer for a unit that does
// not exist: newer versions print "not-found", while older ones (before about
// 254) fail with "Failed to get unit file state for <unit>: No such file or
// directory". A phrase counts only when the answer names the unit, so a manager
// failure such as "Failed to connect to bus: No such file or directory" is never
// taken for a missing unit.
func isMissingSystemdUnit(output, unit string) bool {
	lower := strings.ToLower(strings.TrimSpace(output))
	if lower == "not-found" {
		return true
	}
	if !strings.Contains(lower, strings.ToLower(unit)) {
		return false
	}
	return strings.Contains(lower, "not found") || strings.Contains(lower, "not-found") || strings.Contains(lower, "not loaded") || strings.Contains(lower, "does not exist") || strings.Contains(lower, "no such file or directory")
}

func isInactiveSystemdUnit(output, unit string) bool {
	lower := strings.ToLower(strings.TrimSpace(output))
	return lower == "inactive" || lower == "unknown" || isMissingSystemdUnit(output, unit)
}

func isDisabledSystemdUnit(output, unit string) bool {
	lower := strings.ToLower(strings.TrimSpace(output))
	return lower == "disabled" || lower == "static" || isMissingSystemdUnit(output, unit)
}

func partialAutoRemovalError(deps autoUpdateDeps, detail string) error {
	var remaining []string
	for _, name := range []string{autoServiceName, autoTimerName} {
		if _, err := os.Stat(filepath.Join(deps.paths.systemdDir, name)); err == nil {
			remaining = append(remaining, name)
		}
	}
	return fmt.Errorf("automatic-update unit removal was partial (%s); files remaining: %s; running this command again is safe", detail, strings.Join(remaining, ", "))
}

func writeAutoUnit(path, contents string, owner func(string) error) error {
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".anvil-upgrade-unit-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer func() { _ = os.Remove(tmpPath) }()
	if err := tmp.Chmod(0644); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.WriteString(contents); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if owner != nil {
		if err := owner(tmpPath); err != nil {
			return err
		}
	}
	return os.Rename(tmpPath, path)
}

func execSystemctl(args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), systemctlCommandTimeout)
	defer cancel()
	return exec.CommandContext(ctx, "systemctl", args...).CombinedOutput()
}

func step(msg string) { fmt.Printf("\n[→] %s\n", msg) }
func ok(msg string)   { fmt.Printf("  ✓ %s\n", msg) }
func fatal(msg string) {
	_, _ = fmt.Fprintf(os.Stderr, "FATAL: %s\n", msg)
	commandExit(1)
}

var commandExit = os.Exit

var deployAcquireUpgradeLock = acquireUpgradeLock

var deployAutoUpdateEnableLocked = func() error {
	_, err := enableAutomaticUpdatesLocked(defaultAutoUpdateDelay, productionAutoUpdateDeps())
	return err
}

func enableDeployAutoUpdate(enabled, dryRun bool) {
	if enabled && !dryRun {
		if err := deployAutoUpdateEnableLocked(); err != nil {
			fatal("enable automatic updates: " + err.Error())
		}
	}
}
