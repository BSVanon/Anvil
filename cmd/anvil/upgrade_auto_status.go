package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/BSVanon/Anvil/internal/doctor"
	anvilrelease "github.com/BSVanon/Anvil/internal/release"
	"github.com/BSVanon/Anvil/internal/updatepolicy"
)

// automaticUpdateStatus is the node's own view, for GET /admin/upgrade. It
// never parses unit files: root's recorded judgment of this node's unit,
// re-checked against the files, decides whether the node is recognized, and
// a refusal is reported by its own cause (unit_unrecognized with root's
// reason, unit_changed or unit_unchecked), never as desired_missing. With no
// node data directory there is no node of its own to report, and the answer
// is root's view.
func automaticUpdateStatus(deps autoUpdateDeps) (updatepolicy.Status, error) {
	if deps.paths.nodeDataDir == "" {
		return automaticRootUpdateStatus(deps)
	}
	status := updatepolicy.Status{}
	target, refusal := daemonNodeTarget(deps, deps.paths.nodeDataDir)
	if refusal != nil {
		status.DesiredReason, status.UnitReason = refusal.code, refusal.reason
		finishAutomaticStatus(deps, &status, nil)
		return status, nil
	}
	finishAutomaticStatus(deps, &status, &target)
	return status, nil
}

// automaticRootUpdateStatus is root's view, for `anvil upgrade auto status`:
// root judges every node unit from systemd, as each root path does.
func automaticRootUpdateStatus(deps autoUpdateDeps) (updatepolicy.Status, error) {
	return rootUpdateStatus(deps, false)
}

func rootUpdateStatus(deps autoUpdateDeps, useDaemonAdvice bool) (updatepolicy.Status, error) {
	status := updatepolicy.Status{}
	targets, _, err := scanRootAutoServiceTargets(deps)
	if err != nil {
		return status, fmt.Errorf("scan node units: %w", err)
	}
	var selected *autoServiceTarget
	if effective, ok := effectiveAutomaticPolicyFromTargets(targets, deps); ok {
		selected = &effective.Target
	} else if len(targets) > 0 {
		selected = &targets[0]
	}
	if selected == nil {
		status.DesiredReason = updatepolicy.ReasonUnitUnrecognized
	}
	finishAutomaticStatus(deps, &status, selected)
	status.Advice = automaticStatusAdvice(deps, status)
	if useDaemonAdvice {
		configPath := defaultConfigPath()
		if selected != nil && selected.ConfigPath != "" {
			configPath = selected.ConfigPath
		}
		if advice, ok := daemonUpdateAdvice(configPath); ok {
			status.Advice = advice
		}
	}
	return status, nil
}

func daemonUpdateAdvice(configPath string) (string, bool) {
	cfg, err := loadOperatorConfigCLI(configPath)
	if err != nil {
		return "", false
	}
	value, err := boxAdminCall(cfg, http.MethodGet, "/admin/upgrade", nil)
	if err != nil || value == nil {
		return "", false
	}
	raw, exists := value["advice"]
	if !exists {
		return "", true
	}
	advice, ok := raw.(string)
	return advice, ok
}

func automaticStatusAdvice(deps autoUpdateDeps, status updatepolicy.Status) string {
	if status.Observed != nil {
		comparison, err := semverCompare(status.Observed.LatestVersion, deps.current)
		if err == nil && comparison > 0 && doctorUpgradeInstallBlocked(deps) {
			return doctor.UpgradeAdvice(false, "")
		}
	}
	return ""
}

func finishAutomaticStatus(deps autoUpdateDeps, status *updatepolicy.Status, selected *autoServiceTarget) {
	if selected != nil {
		desired, reason, _ := deps.scope.ReadDesired(selected.DataDir, selected.UID, deps.now().UTC())
		if reason == updatepolicy.ReasonValid {
			status.Desired = &desired
		} else {
			status.DesiredReason = reason
		}
	}
	observed, reason, _ := deps.scope.ReadObserved(deps.paths.observedPath)
	if reason == "" {
		status.Observed = &observed
	} else {
		status.ObservedReason = reason
	}
	if selected != nil && status.Observed != nil {
		status.EffectiveFromThisNode = observed.Effective.SourceService == selected.Service
	}
	status.TimerInstalled = automaticTimerInstalled(deps.paths.systemdDir, deps.scope.UID)
}

// automaticTimerInstalled is the one timer_installed predicate for root's
// status and the node's API: both scheduler files are this release's
// renders, root-owned and writable by no one else, and the timer is enabled
// (its timers.target.wants link points at the file). It reads files only,
// so the node daemon evaluates it exactly as root does. Doctor's unit check
// adds what only systemd can report.
func automaticTimerInstalled(systemdDir string, rootUID int) bool {
	timerPath := filepath.Join(systemdDir, autoTimerName)
	service, serviceOK := readTrustedUnit(filepath.Join(systemdDir, autoServiceName), rootUID)
	timer, timerOK := readTrustedUnit(timerPath, rootUID)
	if !serviceOK || !timerOK || string(service) != renderAutoService() || string(timer) != renderAutoTimer() {
		return false
	}
	link := filepath.Join(systemdDir, "timers.target.wants", autoTimerName)
	target, err := os.Readlink(link)
	if err != nil {
		return false
	}
	if !filepath.IsAbs(target) {
		target = filepath.Join(filepath.Dir(link), target)
	}
	return filepath.Clean(target) == timerPath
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

func printAutomaticUpdateStatus(status updatepolicy.Status, asJSON bool) {
	if asJSON {
		raw, _ := json.MarshalIndent(status, "", "  ")
		fmt.Println(string(raw))
		return
	}
	if status.Desired == nil {
		fmt.Printf("Desired policy: unavailable (%s)\n", status.DesiredReason)
	} else {
		fmt.Printf("Automatic updates: %v\n", status.Desired.Enabled)
		fmt.Printf("Delay: %s\n", time.Duration(status.Desired.DelaySeconds)*time.Second)
		fmt.Printf("Generation: %d\n", status.Desired.Generation)
	}
	fmt.Printf("Timer installed: %v\n", status.TimerInstalled)
	if status.Observed == nil {
		fmt.Printf("Observed policy: unavailable (%s)\n", status.ObservedReason)
	} else {
		fmt.Printf("Last root check: %s (%s)\n", time.Unix(status.Observed.CheckedAt, 0).UTC().Format(time.RFC3339), status.Observed.Outcome)
		fmt.Printf("Running version: %s\n", status.Observed.RunningVersion)
		if status.Observed.DiscoveryIncomplete {
			fmt.Printf("Discovery scan: incomplete (%s)\n", status.Observed.DiscoveryBound)
		}
		if status.Observed.Result != "" {
			fmt.Printf("Result: %s\n", status.Observed.Result)
		}
		if status.Observed.EligibleAt != "" {
			fmt.Printf("Eligible at: %s\n", status.Observed.EligibleAt)
		}
		if status.Observed.Message != "" {
			fmt.Printf("Message: %s\n", status.Observed.Message)
		}
	}
}

func autoRunSummary(result autoRunResult) string {
	if anvilrelease.ValidTag(result.Release) != nil {
		result.Release = ""
	}
	if result.Result == "waiting" && result.EligibleAt != nil && result.Release != "" {
		summary := fmt.Sprintf("automatic update: waiting: %s can be installed after %s", result.Release, formatAutoTime(*result.EligibleAt))
		if result.DiscoveryIncomplete {
			summary += fmt.Sprintf("; chain discovery scan incomplete at %s", result.DiscoveryBound)
		}
		return summary
	}
	release := ""
	if result.Release != "" {
		release = result.Release + ": "
	}
	summary := fmt.Sprintf("automatic update: %s: %s%s", result.Result, release, result.Message)
	if result.DiscoveryIncomplete && !strings.Contains(summary, "discovery scan incomplete") {
		summary += fmt.Sprintf("; chain discovery scan incomplete at %s", result.DiscoveryBound)
	}
	return summary
}
