package main

import (
	"context"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/updatepolicy"
)

// doctorAutoCheck is one doctor line. A Notice is printed as a warning and
// is not counted as an issue.
type doctorAutoCheck struct {
	Name    string
	Healthy bool
	Notice  bool
	Message string
}

func doctorAutomaticUpdateChecks(deps autoUpdateDeps, remediate bool) []doctorAutoCheck {
	checks := make([]doctorAutoCheck, 0, 7)
	if remediate {
		if os.Geteuid() != 0 {
			checks = append(checks, doctorAutoCheck{Name: "automatic-update remediation", Message: "root is required"})
		} else {
			checks = append(checks, doctorAutomaticUpdateRemediation(deps)...)
		}
	}
	return append(checks, doctorAutomaticUpdateReport(deps)...)
}

// recordedOffMessage names what a migration did when it found desired state
// but no scheduler units.
const recordedOffMessage = "scheduler units were absent while desired state was present (an older release removes them on 'auto off'); " +
	"automatic updates were recorded off; run 'sudo anvil upgrade auto on' to re-enable them"

// doctorAutomaticUpdateRemediation runs the migration and names each node
// that had no desired state, and an off choice it recorded.
func doctorAutomaticUpdateRemediation(deps autoUpdateDeps) []doctorAutoCheck {
	rewritten := ensureExecStartPreHookIn(deps.paths.systemdDir)
	rewritten += ensurePrivateTmpIn(deps.paths.systemdDir)
	rewritten += ensureGatewayCapabilitiesIn(deps.paths.systemdDir)
	if rewritten > 0 {
		if deps.systemctl == nil {
			return []doctorAutoCheck{{Name: "automatic-update remediation", Message: "unit migration failed"}}
		}
		if _, err := deps.systemctl("daemon-reload"); err != nil {
			return []doctorAutoCheck{{Name: "automatic-update remediation", Message: "unit migration failed"}}
		}
	}
	report, err := migrateAutomaticUpdatesReport(deps, nil)
	var checks []doctorAutoCheck
	if report.RecordedOff {
		checks = append(checks, doctorAutoCheck{Name: "automatic-update remediation", Notice: true, Message: recordedOffMessage})
	}
	if len(report.Missing) > 0 {
		checks = append(checks, doctorAutoCheck{Name: "automatic-update remediation", Notice: true, Message: missingDesiredMessage(report.Missing, report.MissingPolicy)})
	}
	if err != nil {
		checks = append(checks, doctorAutoCheck{Name: "automatic-update remediation", Message: "unit migration failed"})
	}
	return checks
}

func readDoctorUpdateObservation() *updatepolicy.Observed {
	deps := autoUpdateDepsProvider()
	observed, reason, _ := deps.scope.ReadObserved(deps.paths.observedPath)
	if reason != "" {
		return nil
	}
	return &observed
}

func doctorUpgradePolicyCurrent(ctx context.Context, observed updatepolicy.Effective) bool {
	deps := autoUpdateDepsProvider()
	judgments, err := inspectNodeUnits(deps, false)
	candidates, reasons := policiesFromJudgments(deps, judgments, err)
	for _, reason := range reasons {
		if reason == updatepolicy.ReasonUnsafe {
			return false
		}
	}
	current, ok := effectiveAutomaticPolicy(candidates)
	return ok && current.Desired.Enabled && current.Target.Service == observed.SourceService &&
		current.Desired.Generation == observed.Generation && current.Desired.DelaySeconds == observed.DelaySeconds &&
		automaticSchedulerActive(ctx, deps) && !doctorUpgradeInstallBlocked(deps)
}

func doctorUpgradeInstallBlocked(deps autoUpdateDeps) bool {
	state, err := readAutoUpdateState(deps.paths.statePath, deps.scope)
	return err != nil || state.Installing != nil
}

func writeDoctorLatestRelease(running, latest string, observed *updatepolicy.Observed, now time.Time) {
	probeFailed := latest == ""
	latest = doctor.UpgradeRelease(latest, observed, now, running)
	if latest == "" || (probeFailed && observed != nil && observed.Result == "skipped") {
		warn("could not check GitHub for latest release")
	}
	switch {
	case latest == "":
		return
	case versionNewerOrEqual(running, strings.TrimPrefix(latest, "v")):
		pass("up to date (latest release: %s)", latest)
	default:
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		automatic, eligibleAt := doctor.ScheduledUpgrade(ctx, observed, now, running, latest, doctorUpgradePolicyCurrent)
		advice := doctor.UpgradeAdvice(automatic, eligibleAt)
		if automatic {
			pass("update available: %s → %s", latest, advice)
		} else {
			warn("update available: %s → %s", latest, advice)
		}
	}
}

func doctorAutomaticUpdateReport(deps autoUpdateDeps) []doctorAutoCheck {
	return doctorAutomaticUpdateReportFrom(deps, true)
}

// doctorAutomaticUpdateReportFrom is the report; record says whether root
// records its unit judgment in each node's data directory. The root
// observation timer only observes, so it does not record.
func doctorAutomaticUpdateReportFrom(deps autoUpdateDeps, record bool) []doctorAutoCheck {
	checks := make([]doctorAutoCheck, 0, 6)
	unitsOK, unitsMessage, _ := automaticUnitsCondition(deps)
	checks = append(checks, doctorAutoCheck{Name: "automatic-update units", Healthy: unitsOK, Message: unhealthyMessage(unitsOK, unitsMessage)})

	judgments, judgeErr := inspectNodeUnits(deps, record)
	candidates, reasons := policiesFromJudgments(deps, judgments, judgeErr)
	desiredOK := len(reasons) > 0
	for _, reason := range reasons {
		if reason != updatepolicy.ReasonValid {
			desiredOK = false
		}
	}
	checks = append(checks, doctorAutoCheck{Name: "automatic-update desired state", Healthy: desiredOK, Message: desiredStateHealthMessage(desiredOK, reasons, judgments)})

	observed, observedReason, _ := deps.scope.ReadObserved(deps.paths.observedPath)
	now := deps.now().UTC()
	awaitingFirstTrigger := observedReason == "observed_missing" && automaticTimerHasNotTriggeredSinceBoot(deps)
	if awaitingFirstTrigger {
		checks = append(checks, doctorAutoCheck{
			Name:    "automatic-update observation",
			Notice:  true,
			Message: "no root observation since boot; the next anvil_upgrade.timer run writes it, or run 'sudo systemctl start anvil_upgrade.service'",
		})
	} else {
		observedOK := observedReason == "" && observed.CheckedAt <= now.Unix()+300 && now.Unix()-observed.CheckedAt < int64(2*time.Hour/time.Second)
		checks = append(checks, doctorAutoCheck{Name: "automatic-update observation", Healthy: observedOK, Message: unhealthyMessage(observedOK, "root observation is missing, invalid, or stale")})
	}

	keyOK := deps.hasKeys() == nil
	checks = append(checks, doctorAutoCheck{Name: "automatic-update trusted key", Healthy: keyOK, Message: unhealthyMessage(keyOK, "compiled trusted release key is missing")})

	if !awaitingFirstTrigger {
		effective, haveEffective := effectiveAutomaticPolicy(candidates)
		caughtUp := haveEffective && observedReason == ""
		if caughtUp && (observed.Effective.Generation != effective.Desired.Generation || observed.Effective.SourceService != effective.Target.Service) {
			caughtUp = now.Unix()-effective.Desired.UpdatedAt < int64(2*time.Hour/time.Second)
		}
		checks = append(checks, doctorAutoCheck{Name: "automatic-update generation", Healthy: caughtUp, Message: unhealthyMessage(caughtUp, "root observation has not caught up within two hours")})
	}

	checks = append(checks, nodeAgreementChecks(candidates)...)
	if message := automaticDropInsMessage(deps, judgments); message != "" {
		checks = append(checks, doctorAutoCheck{Name: "automatic-update drop-ins", Notice: true, Message: message})
	}
	return checks
}

func automaticTimerHasNotTriggeredSinceBoot(deps autoUpdateDeps) bool {
	if deps.systemctl == nil {
		return false
	}
	output, err := deps.systemctl("show", "-p", "ActiveState", "-p", "LastTriggerUSecMonotonic", autoTimerName)
	if err != nil {
		return false
	}
	properties := make(map[string]string)
	for _, line := range strings.Split(output, "\n") {
		if key, value, ok := strings.Cut(line, "="); ok {
			properties[key] = value
		}
	}
	lastTrigger, present := properties["LastTriggerUSecMonotonic"]
	if !present || properties["ActiveState"] != "active" {
		return false
	}
	switch strings.TrimSpace(lastTrigger) {
	case "0", "", "n/a":
		return true
	default:
		return false
	}
}

// automaticDropInsMessage names, as information, every drop-in systemd
// reports for the scheduler units and the node units. A drop-in is accepted
// whenever the values root relies on still match.
func automaticDropInsMessage(deps autoUpdateDeps, judgments []nodeJudgment) string {
	var parts []string
	service, timer, err := inspectAutomaticUnits(deps)
	if err == nil {
		for _, unit := range []struct {
			name string
			info effectiveUnit
		}{{autoServiceName, service.info}, {autoTimerName, timer.info}} {
			if dropIns := strings.Fields(unit.info.DropInPaths); len(dropIns) != 0 {
				parts = append(parts, unit.name+": "+strings.Join(dropIns, ", "))
			}
		}
	}
	for _, judgment := range judgments {
		if len(judgment.DropIns) != 0 {
			parts = append(parts, judgment.Service+".service: "+strings.Join(judgment.DropIns, ", "))
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return "systemd applies these drop-ins: " + strings.Join(parts, "; ")
}

func desiredStateHealthMessage(healthy bool, reasons map[string]string, judgments []nodeJudgment) string {
	if healthy {
		return ""
	}
	unitReasons := make(map[string]string, len(judgments))
	for _, judgment := range judgments {
		unitReasons[judgment.Service] = judgment.Reason
	}
	var nodes []string
	for service, reason := range reasons {
		if reason == updatepolicy.ReasonUnitUnrecognized && unitReasons[service] != "" {
			nodes = append(nodes, service+" ("+reason+": "+nodeReasonMessage(unitReasons[service])+")")
		} else if reason != updatepolicy.ReasonValid {
			nodes = append(nodes, service+" ("+reason+")")
		}
	}
	sort.Strings(nodes)
	if len(nodes) == 0 {
		return "node desired state is missing, unsafe, invalid, or unrecognized"
	}
	return "node desired state is missing, unsafe, invalid, or unrecognized: " + strings.Join(nodes, ", ")
}

func unhealthyMessage(healthy bool, message string) string {
	if healthy {
		return ""
	}
	return message
}

// policiesAgree reports whether every node's desired state says the same
// thing: the same on/off choice and the same delay. Generation and update time
// differ whenever one node's file was written after another's, and do not
// change what root applies.
func policiesAgree(candidates []autoPolicyCandidate) bool {
	if len(candidates) < 2 {
		return true
	}
	first := candidates[0].Desired
	for _, candidate := range candidates[1:] {
		if candidate.Desired.Enabled != first.Enabled || candidate.Desired.DelaySeconds != first.DelaySeconds {
			return false
		}
	}
	return true
}

// filesIdentical reports whether every node's desired-state file holds the same
// record, generation and update time included.
func filesIdentical(candidates []autoPolicyCandidate) bool {
	for _, candidate := range candidates[1:] {
		if candidate.Desired != candidates[0].Desired {
			return false
		}
	}
	return true
}

// nodeAgreementChecks reports whether the nodes' desired-state files agree. A
// disagreement on the on/off choice or the delay is an issue. Files that agree
// on both but differ in generation or update time are only noted, neutrally.
// Either way the node whose file is in effect is named: the newest file wins.
func nodeAgreementChecks(candidates []autoPolicyCandidate) []doctorAutoCheck {
	const name = "automatic-update node agreement"
	if policiesAgree(candidates) {
		check := doctorAutoCheck{Name: name, Healthy: true}
		if len(candidates) < 2 || filesIdentical(candidates) {
			return []doctorAutoCheck{check}
		}
		effective, _ := effectiveAutomaticPolicy(candidates)
		return []doctorAutoCheck{check, {Name: name, Notice: true, Message: "node desired-state files differ in generation or update time but agree on enabled and delay; the file of " + effective.Target.Service + " is in effect (the newest file wins)"}}
	}
	effective, _ := effectiveAutomaticPolicy(candidates)
	return []doctorAutoCheck{{Name: name, Message: "node desired-state files disagree on enabled or delay; the file of " + effective.Target.Service + " is in effect (the newest file wins); 'sudo anvil upgrade auto on' or 'off' writes every node"}}
}

func printDoctorAutomaticUpdateChecks(deps autoUpdateDeps, remediate bool) int {
	issues := 0
	for _, check := range doctorAutomaticUpdateChecks(deps, remediate) {
		if check.Healthy {
			pass("%s", check.Name)
		} else if check.Notice {
			warn("%s: %s", check.Name, check.Message)
		} else {
			fail("%s: %s", check.Name, check.Message)
			issues++
		}
	}
	return issues
}
