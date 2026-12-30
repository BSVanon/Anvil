package main

import (
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/BSVanon/Anvil/internal/updatepolicy"
)

type autoPolicyCandidate struct {
	Target  autoServiceTarget
	Desired updatepolicy.Desired
}

func readAutomaticPolicies(deps autoUpdateDeps) ([]autoPolicyCandidate, map[string]string) {
	judgments, err := judgeNodeUnits(deps)
	return policiesFromJudgments(deps, judgments, err)
}

// policiesFromJudgments reads the desired state of each node root
// recognized; every other node is unit_unrecognized.
func policiesFromJudgments(deps autoUpdateDeps, judgments []nodeJudgment, judgeErr error) ([]autoPolicyCandidate, map[string]string) {
	reasons := make(map[string]string)
	if judgeErr != nil {
		fmt.Fprintf(os.Stderr, "automatic update: %s\n", upgradeDiagnostic("scan node units", judgeErr))
	}
	reportQueryFailures(judgments)
	var candidates []autoPolicyCandidate
	for _, judgment := range judgments {
		if judgment.Reason != "" {
			reasons[judgment.Service] = updatepolicy.ReasonUnitUnrecognized
			continue
		}
		target := judgment.Target
		desired, reason, readErr := deps.scope.ReadDesired(target.DataDir, target.UID, deps.now().UTC())
		reasons[target.Service] = reason
		if readErr != nil {
			fmt.Fprintf(os.Stderr, "automatic update: %s\n", upgradeDiagnostic("node desired state refused; check automatic-update policy for the node", readErr))
		}
		if reason == updatepolicy.ReasonValid {
			candidates = append(candidates, autoPolicyCandidate{Target: target, Desired: desired})
		}
	}
	if judgeErr != nil {
		return nil, reasons
	}
	return candidates, reasons
}

func effectiveAutomaticPolicy(candidates []autoPolicyCandidate) (autoPolicyCandidate, bool) {
	if len(candidates) == 0 {
		return autoPolicyCandidate{}, false
	}
	effective := candidates[0]
	for _, candidate := range candidates[1:] {
		if candidate.Desired.UpdatedAt > effective.Desired.UpdatedAt ||
			(candidate.Desired.UpdatedAt == effective.Desired.UpdatedAt && !candidate.Desired.Enabled && effective.Desired.Enabled) ||
			(candidate.Desired.UpdatedAt == effective.Desired.UpdatedAt && candidate.Desired.Enabled == effective.Desired.Enabled && candidate.Target.Service < effective.Target.Service) {
			effective = candidate
		}
	}
	return effective, true
}

func allDesiredFilesMissing(reasons map[string]string) bool {
	found := false
	for _, reason := range reasons {
		switch reason {
		case updatepolicy.ReasonMissing:
			found = true
		case updatepolicy.ReasonUnitUnrecognized:
		default:
			return false
		}
	}
	return found
}

func effectiveAutomaticPolicyFromTargets(targets []autoServiceTarget, deps autoUpdateDeps) (autoPolicyCandidate, bool) {
	var candidates []autoPolicyCandidate
	for _, target := range targets {
		desired, reason, _ := deps.scope.ReadDesired(target.DataDir, target.UID, deps.now().UTC())
		if reason == updatepolicy.ReasonValid {
			candidates = append(candidates, autoPolicyCandidate{Target: target, Desired: desired})
		}
	}
	return effectiveAutomaticPolicy(candidates)
}

func automaticPolicyRun(legacyDelay *time.Duration, deps autoUpdateDeps) autoRunResult {
	candidates, reasons := readAutomaticPolicies(deps)
	unlock, acquired, err := deps.lock(deps.paths.lockPath)
	if err != nil {
		result := autoRunResult{Result: "failed", Message: "take upgrade lock"}
		result = recordAutomaticObservation(deps, autoPolicyCandidate{}, reasons, "install_failed", result)
		fmt.Fprintf(os.Stderr, "automatic update: %s\n", upgradeDiagnostic("take upgrade lock", err))
		return result
	}
	if !acquired {
		result := autoRunResult{Result: "lock_busy", Message: "another upgrade is running"}
		effective, _ := effectiveAutomaticPolicy(candidates)
		return recordAutomaticObservation(deps, effective, reasons, "lock_busy", result)
	}
	defer unlock()
	candidates, reasons = readAutomaticPolicies(deps)
	if len(candidates) == 0 && allDesiredFilesMissing(reasons) {
		report, err := migrateAutomaticUpdatesReport(deps, legacyDelay)
		if len(report.Missing) > 0 {
			fmt.Fprintf(os.Stderr, "automatic update: %s\n", missingDesiredMessage(report.Missing, report.MissingPolicy))
		}
		if err != nil {
			fmt.Fprintf(os.Stderr, "automatic update: %s\n", upgradeDiagnostic("migration", err))
			result := autoRunResult{Result: "failed", Message: "migrate automatic-update policy"}
			return recordAutomaticObservation(deps, autoPolicyCandidate{}, reasons, "install_failed", result)
		}
		candidates, reasons = readAutomaticPolicies(deps)
	}
	effective, ok := effectiveAutomaticPolicy(candidates)
	if !ok {
		outcome := refusedPolicyOutcome(reasons)
		result := autoRunResult{Result: outcome, Message: "no valid desired state"}
		return recordAutomaticObservation(deps, effective, reasons, outcome, result)
	}
	if !effective.Desired.Enabled {
		result := autoRunResult{Result: "disabled", Message: "automatic updates are disabled"}
		return recordAutomaticObservation(deps, effective, reasons, "disabled", result)
	}
	if err := deps.hasKeys(); err != nil {
		fmt.Fprintf(os.Stderr, "automatic update: %s\n", upgradeDiagnostic("trusted release key", err))
		result := autoRunResult{Result: "failed", Message: "no trusted release key"}
		return recordAutomaticObservation(deps, effective, reasons, "no_trusted_key", result)
	}
	inner := deps
	inner.lock = func(string) (func(), bool, error) { return func() {}, true, nil }
	inner.commitInstall = func(commit func() error) error {
		return commitAutomaticUpgrade(deps, commit)
	}
	if inner.resolveConfig != nil {
		inner.resolve = func() (autoLatestRelease, error) {
			return inner.resolveConfig(effective.Target)
		}
	}
	result := runAutomaticUpdate(time.Duration(effective.Desired.DelaySeconds)*time.Second, inner)
	if result.Result == "disabled" {
		candidates, reasons = readAutomaticPolicies(deps)
		effective, _ = effectiveAutomaticPolicy(candidates)
	}
	return recordAutomaticObservation(deps, effective, reasons, observedOutcome(result), result)
}

// refusedPolicyOutcome names why no node gave a valid policy, by the most
// serious per-node cause: unsafe, then invalid, then an unrecognized unit,
// then a missing file. With no node unit at all, none is recognized.
func refusedPolicyOutcome(reasons map[string]string) string {
	rank := map[string]int{
		updatepolicy.ReasonUnsafe: 4, updatepolicy.ReasonInvalid: 3, updatepolicy.ReasonUnitUnrecognized: 2, updatepolicy.ReasonMissing: 1,
	}
	result := updatepolicy.ReasonUnitUnrecognized
	if len(reasons) != 0 {
		result = updatepolicy.ReasonMissing
	}
	for _, reason := range reasons {
		if rank[reason] > rank[result] {
			result = reason
		}
	}
	return result
}

func observedOutcome(result autoRunResult) string {
	switch result.Result {
	case "installed", "installed_with_warnings":
		return "upgraded"
	case "up_to_date":
		return "up_to_date"
	case "waiting", "backing_off", "held_major", "skipped":
		return "waiting_delay"
	case "busy", "lock_busy":
		return "lock_busy"
	case "disabled":
		return "disabled"
	}
	if strings.HasPrefix(result.Message, "resolve latest release (") {
		return "resolve_failed"
	}
	if strings.Contains(result.Message, "signature") || strings.Contains(result.Message, "checksum") {
		return "verify_failed"
	}
	return "install_failed"
}

func writeAutomaticObservation(deps autoUpdateDeps, policy autoPolicyCandidate, reasons map[string]string, outcome string, result autoRunResult) error {
	latest := ""
	if _, err := parseSemverParts(result.Release); err == nil {
		latest = result.Release
	}
	observed := updatepolicy.Observed{
		CheckedAt: deps.now().UTC().Unix(), PerService: reasons, Outcome: outcome,
		RunningVersion: deps.current, LatestVersion: latest,
		DiscoveryIncomplete: result.DiscoveryIncomplete, DiscoveryBound: result.DiscoveryBound,
		Effective: updatepolicy.Effective{
			Enabled: policy.Desired.Enabled, DelaySeconds: policy.Desired.DelaySeconds,
			Generation: policy.Desired.Generation, SourceService: policy.Target.Service,
		},
	}
	observed.Result = observedRunResult(result.Result)
	observed.Message = updatepolicy.ObservedMessage(observed.Result)
	if result.EligibleAt != nil {
		observed.EligibleAt = formatAutoTime(*result.EligibleAt)
	}
	return deps.scope.WriteObserved(deps.paths.observedPath, observed)
}

func observedRunResult(result string) string {
	switch result {
	case "disabled":
		return "off"
	case "installed_with_warnings":
		return "installed"
	case "busy", "lock_busy":
		return "skipped"
	}
	if updatepolicy.ObservedMessage(result) != "" {
		return result
	}
	return "needs_attention"
}

func recordAutomaticObservation(deps autoUpdateDeps, policy autoPolicyCandidate, reasons map[string]string, outcome string, result autoRunResult) autoRunResult {
	if err := writeAutomaticObservation(deps, policy, reasons, outcome, result); err != nil {
		fmt.Fprintf(os.Stderr, "automatic update: %s\n", upgradeDiagnostic("write observed state", err))
		if result.Result != "installed" && result.Result != "installed_with_warnings" {
			return autoRunResult{Result: "failed", Release: result.Release, Message: "write observed state", DiscoveryIncomplete: result.DiscoveryIncomplete, DiscoveryBound: result.DiscoveryBound}
		}
	}
	return result
}
