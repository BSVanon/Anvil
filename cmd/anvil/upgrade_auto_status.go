package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

func automaticUpdateStatus(deps autoUpdateDeps) (autoStatus, error) {
	state, err := readAutoUpdateState(deps.paths.statePath)
	var stateError *string
	if err != nil {
		message := err.Error()
		stateError = &message
		state = autoUpdateState{Version: autoStateVersion, SkippedReleases: []autoSkippedRelease{}}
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
	unitState, unitErr := deps.systemctl("show", autoTimerName, "--property=UnitFileState", "--value")
	nextValue, nextErr := deps.systemctl("show", autoTimerName, "--property=NextElapseUSecRealtime", "--value")
	var enabled *bool
	var next *string
	var timerError *string
	if unitErr != nil || nextErr != nil {
		message := ""
		if unitErr != nil {
			message = fmt.Sprintf("query timer enablement: %v", unitErr)
		} else {
			message = fmt.Sprintf("query timer next run: %v", nextErr)
		}
		timerError = &message
	} else {
		value := serviceErr == nil && timerErr == nil && strings.TrimSpace(unitState) == "enabled"
		enabled = &value
		next = parseSystemdNextRun(nextValue)
	}
	return autoStatus{
		Enabled:      enabled,
		DelaySeconds: delay, CurrentVersion: deps.current, NextRun: next,
		LastRun: state.LastRun, LastInstalled: state.LastInstalled,
		SkippedReleases: newestSkippedFirst(state.SkippedReleases), NeedsAttention: state.NeedsAttention, Installing: state.Installing,
		StateError: stateError, TimerError: timerError,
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
	if status.Enabled == nil {
		fmt.Println("Automatic updates: unknown")
	} else {
		fmt.Printf("Automatic updates: %v\n", *status.Enabled)
	}
	fmt.Printf("Delay: %s\n", time.Duration(status.DelaySeconds)*time.Second)
	fmt.Printf("Current version: %s\n", status.CurrentVersion)
	if status.NextRun == nil {
		fmt.Println("Next run: not scheduled")
	} else {
		fmt.Println("Next run: " + *status.NextRun)
	}
	if status.LastRun != nil {
		eligible := "not applicable"
		if status.LastRun.EligibleAt != nil {
			eligible = *status.LastRun.EligibleAt
		}
		fmt.Printf("Last run: %s (%s), release %s, eligible at %s: %s\n", status.LastRun.At, status.LastRun.Result, status.LastRun.Release, eligible, status.LastRun.Message)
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
	if status.Installing != nil {
		fmt.Printf("Installing marker: %s from %s at %s\nRun anvil doctor, then: sudo anvil upgrade auto on\n", status.Installing.Release, status.Installing.From, status.Installing.StartedAt)
	}
	if status.StateError != nil {
		fmt.Println("State error: " + *status.StateError)
	}
	if status.TimerError != nil {
		fmt.Println("Timer error: " + *status.TimerError)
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
