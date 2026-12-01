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
		status, err := automaticRootUpdateStatus(deps)
		if err != nil {
			fatal(err.Error())
		}
		printAutomaticUpdateStatus(status, *asJSON)
	case "run":
		fs := flag.NewFlagSet("upgrade auto run", flag.ExitOnError)
		delay := fs.Duration("delay", defaultAutoUpdateDelay, "minimum release age before installation")
		policy := fs.String("policy", "", "root policy source marker")
		_ = fs.Parse(args[1:])
		if err := validateAutoDelay(*delay); err != nil {
			fatal(err.Error())
		}
		policySet := false
		fs.Visit(func(current *flag.Flag) { policySet = policySet || current.Name == "policy" })
		if err := validateAutoPolicyMarker(*policy, policySet); err != nil {
			fatal(err.Error())
		}
		assertRoot()
		var legacyDelay *time.Duration
		fs.Visit(func(current *flag.Flag) {
			if current.Name == "delay" {
				legacyDelay = delay
			}
		})
		result := automaticPolicyRun(legacyDelay, deps)
		fmt.Println(autoRunSummary(result))
		if code := automaticRunExitCode(result); code != 0 {
			commandExit(code)
		}
	default:
		fatal("usage: anvil upgrade auto on|off|status|run")
	}
}

func automaticRunExitCode(result autoRunResult) int {
	if result.Result == "failed" || result.Result == "needs_attention" {
		return 1
	}
	return 0
}

func validateAutoDelay(delay time.Duration) error {
	if delay < 0 || delay > maxAutoUpdateDelay {
		return fmt.Errorf("--delay must be between 0 and %s", formatAutoDelay(maxAutoUpdateDelay))
	}
	return nil
}

func validateAutoPolicyMarker(value string, present bool) error {
	if present && value != "desired" {
		return errors.New("--policy must be desired")
	}
	return nil
}

func formatAutoDelay(delay time.Duration) string {
	if delay%time.Hour == 0 {
		return strconv.FormatInt(int64(delay/time.Hour), 10) + "h"
	}
	return delay.String()
}

func renderAutoService() string {
	return "[Unit]\n" +
		"Description=Anvil automatic update\n" +
		"Wants=network-online.target time-sync.target\n" +
		"After=network-online.target time-sync.target\n\n" +
		"[Service]\n" +
		"Type=oneshot\n" +
		"ExecStart=/usr/local/bin/anvil upgrade auto run --policy=desired\n" +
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
	if err := ensureAutomaticUnitsReplaceable(deps); err != nil {
		return result, err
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
	targets, _, err := scanRootAutoServiceTargets(deps)
	if err != nil {
		return result, fmt.Errorf("scan node units: %w", err)
	}
	if _, err := writePolicyToTargets(targets, true, delay, deps.now().UTC(), deps.scope); err != nil {
		return result, err
	}
	if err := installAutomaticUpdateUnits(deps); err != nil {
		return result, err
	}
	return result, nil
}

func disableAutomaticUpdates(deps autoUpdateDeps) (bool, error) {
	unlock, acquired, err := deps.lock(deps.paths.lockPath)
	if err != nil {
		return false, fmt.Errorf("take upgrade lock: %w", err)
	}
	if !acquired {
		return true, errors.New("an upgrade is running; run this again when it finishes")
	}
	defer unlock()
	// Off is written even when the scheduler units are refused: the policy
	// stops updates, and the refusal is still reported as a failure.
	targets, _, err := scanRootAutoServiceTargets(deps)
	if err != nil {
		return false, fmt.Errorf("scan node units: %w", err)
	}
	delay := defaultAutoUpdateDelay
	if effective, ok := effectiveAutomaticPolicyFromTargets(targets, deps); ok {
		delay = time.Duration(effective.Desired.DelaySeconds) * time.Second
	}
	if _, err := writePolicyToTargets(targets, false, delay, deps.now().UTC(), deps.scope); err != nil {
		return false, err
	}
	if err := installAutomaticUpdateUnits(deps); err != nil {
		return false, fmt.Errorf("desired policy is off, but scheduler reconciliation failed: %w", err)
	}
	return false, nil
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
