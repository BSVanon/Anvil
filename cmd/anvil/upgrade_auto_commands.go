package main

import (
	"encoding/json"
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

func cmdUpgradeAuto(args []string) {
	if len(args) == 0 {
		fatal("usage: anvil upgrade auto on|off|status|run")
	}
	deps := productionAutoUpdateDeps()
	switch args[0] {
	case "on":
		fs := flag.NewFlagSet("upgrade auto on", flag.ExitOnError)
		delay := fs.Duration("delay", defaultAutoUpdateDelay, "minimum release age before installation")
		_ = fs.Parse(args[1:])
		if err := validateAutoDelay(*delay); err != nil {
			fatal(err.Error())
		}
		assertRoot()
		if err := enableAutomaticUpdates(*delay, deps); err != nil {
			fatal(err.Error())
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
		"Wants=network-online.target\n" +
		"After=network-online.target\n\n" +
		"[Service]\n" +
		"Type=oneshot\n" +
		"ExecStart=/usr/local/bin/anvil upgrade auto run --delay " + formatAutoDelay(delay) + "\n" +
		"TimeoutStartSec=1h\n"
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

func enableAutomaticUpdates(delay time.Duration, deps autoUpdateDeps) error {
	if err := validateAutoDelay(delay); err != nil {
		return err
	}
	if err := deps.hasKeys(); err != nil {
		return fmt.Errorf("automatic updates require a compiled-in trusted release key: %w", err)
	}
	state, err := readAutoUpdateState(deps.paths.statePath)
	if err != nil {
		return err
	}
	state.NeedsAttention = nil
	if err := writeAutoUpdateState(deps.paths.statePath, state, deps.owner); err != nil {
		return err
	}
	if err := writeAutoUnit(filepath.Join(deps.paths.systemdDir, autoServiceName), renderAutoService(delay), deps.owner); err != nil {
		return err
	}
	if err := writeAutoUnit(filepath.Join(deps.paths.systemdDir, autoTimerName), renderAutoTimer(), deps.owner); err != nil {
		return err
	}
	if _, err := deps.systemctl("daemon-reload"); err != nil {
		return fmt.Errorf("systemctl daemon-reload: %w", err)
	}
	if _, err := deps.systemctl("enable", "--now", autoTimerName); err != nil {
		return fmt.Errorf("enable automatic-update timer: %w", err)
	}
	return nil
}

func disableAutomaticUpdates(deps autoUpdateDeps) (bool, error) {
	active, _ := deps.systemctl("is-active", autoServiceName)
	_, _ = deps.systemctl("disable", "--now", autoTimerName)
	for _, name := range []string{autoServiceName, autoTimerName} {
		if err := os.Remove(filepath.Join(deps.paths.systemdDir, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return false, err
		}
	}
	if _, err := deps.systemctl("daemon-reload"); err != nil {
		return false, fmt.Errorf("systemctl daemon-reload: %w", err)
	}
	return strings.TrimSpace(active) == "active" || strings.TrimSpace(active) == "activating", nil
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

func automaticUpdateStatus(deps autoUpdateDeps) (autoStatus, error) {
	state, err := readAutoUpdateState(deps.paths.statePath)
	if err != nil {
		return autoStatus{}, err
	}
	serviceRaw, serviceErr := os.ReadFile(filepath.Join(deps.paths.systemdDir, autoServiceName))
	_, timerErr := os.Stat(filepath.Join(deps.paths.systemdDir, autoTimerName))
	delay := int64(0)
	if serviceErr == nil {
		match := serviceDelayPattern.FindSubmatch(serviceRaw)
		if len(match) == 2 {
			if parsed, parseErr := time.ParseDuration(string(match[1])); parseErr == nil {
				delay = int64(parsed / time.Second)
			}
		}
	}
	unitState, _ := deps.systemctl("show", autoTimerName, "--property=UnitFileState", "--value")
	nextValue, _ := deps.systemctl("show", autoTimerName, "--property=NextElapseUSecRealtime", "--value", "--timestamp=unix")
	next := parseSystemdNextRun(nextValue)
	return autoStatus{
		Enabled:      serviceErr == nil && timerErr == nil && strings.TrimSpace(unitState) == "enabled",
		DelaySeconds: delay, CurrentVersion: deps.current, NextRun: next,
		LastRun: state.LastRun, LastInstalled: state.LastInstalled,
		SkippedReleases: newestSkippedFirst(state.SkippedReleases), NeedsAttention: state.NeedsAttention,
	}, nil
}

func parseSystemdNextRun(value string) *string {
	value = strings.TrimSpace(value)
	if value == "" || value == "n/a" {
		return nil
	}
	if strings.HasPrefix(value, "@") {
		seconds, err := strconv.ParseFloat(strings.TrimPrefix(value, "@"), 64)
		if err == nil {
			formatted := formatAutoTime(time.Unix(0, int64(seconds*float64(time.Second))))
			return &formatted
		}
	}
	layouts := []string{time.RFC3339, "Mon 2006-01-02 15:04:05 MST", "Mon 2006-01-02 15:04:05 MST -0700"}
	for _, layout := range layouts {
		if parsed, err := time.Parse(layout, value); err == nil {
			formatted := formatAutoTime(parsed)
			return &formatted
		}
	}
	return nil
}

func printAutomaticUpdateStatus(status autoStatus, asJSON bool) {
	if asJSON {
		raw, _ := json.MarshalIndent(status, "", "  ")
		fmt.Println(string(raw))
		return
	}
	fmt.Printf("Automatic updates: %v\n", status.Enabled)
	fmt.Printf("Delay: %s\n", time.Duration(status.DelaySeconds)*time.Second)
	fmt.Printf("Current version: %s\n", status.CurrentVersion)
	if status.NextRun == nil {
		fmt.Println("Next run: not scheduled")
	} else {
		fmt.Println("Next run: " + *status.NextRun)
	}
	if status.LastRun != nil {
		fmt.Printf("Last run: %s (%s): %s\n", status.LastRun.At, status.LastRun.Result, status.LastRun.Message)
	}
	if status.LastInstalled != nil {
		fmt.Printf("Last installed: %s at %s\n", status.LastInstalled.Release, status.LastInstalled.At)
	}
	for _, skipped := range status.SkippedReleases {
		fmt.Printf("Skipped: %s at %s: %s\n", skipped.Release, skipped.At, skipped.Reason)
	}
	if status.NeedsAttention != nil {
		fmt.Printf("Needs attention: %s at %s\nRun: sudo anvil upgrade auto on\n", status.NeedsAttention.Reason, status.NeedsAttention.At)
	}
}

func autoRunSummary(result autoRunResult) string {
	if result.Result == "waiting" && result.EligibleAt != nil {
		return fmt.Sprintf("automatic update: waiting: %s can be installed after %s", result.Release, formatAutoTime(*result.EligibleAt))
	}
	release := ""
	if result.Release != "" {
		release = result.Release + ": "
	}
	return fmt.Sprintf("automatic update: %s: %s%s", result.Result, release, result.Message)
}

func execSystemctl(args ...string) ([]byte, error) {
	return exec.Command("systemctl", args...).CombinedOutput()
}

func step(msg string) { fmt.Printf("\n[→] %s\n", msg) }
func ok(msg string)   { fmt.Printf("  ✓ %s\n", msg) }
func fatal(msg string) {
	_, _ = fmt.Fprintf(os.Stderr, "FATAL: %s\n", msg)
	os.Exit(1)
}

var deployAutoUpdateEnable = func() error {
	return enableAutomaticUpdates(defaultAutoUpdateDelay, productionAutoUpdateDeps())
}

func enableDeployAutoUpdate(enabled, dryRun bool) {
	if enabled && !dryRun {
		if err := deployAutoUpdateEnable(); err != nil {
			fatal("enable automatic updates: " + err.Error())
		}
	}
}
