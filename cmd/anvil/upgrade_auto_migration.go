package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/BSVanon/Anvil/internal/updatepolicy"
)

const (
	automaticInstallMarkerName     = "scheduler-installed-v390"
	automaticInstallMarkerContents = "automatic-update-scheduler-v1\n"
)

func automaticInstallMarkerPath(deps autoUpdateDeps) string {
	return filepath.Join(filepath.Dir(deps.paths.statePath), automaticInstallMarkerName)
}

func automaticInstallMarkerPresent(deps autoUpdateDeps) (bool, error) {
	raw, err := deps.scope.ReadRootFile(automaticInstallMarkerPath(deps), int64(len(automaticInstallMarkerContents)))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, errors.New("automatic-update install marker is unreadable")
	}
	if string(raw) != automaticInstallMarkerContents {
		return false, errors.New("automatic-update install marker is invalid")
	}
	return true, nil
}

func migrateAutomaticUpdates(deps autoUpdateDeps, legacyDelay *time.Duration) error {
	_, err := migrateAutomaticUpdatesReport(deps, legacyDelay)
	return err
}

// migrationReport is what a migration did that doctor and the run name: the
// nodes that had no desired state, and whether the operator's off choice was
// recorded because an older release had removed the scheduler units.
type migrationReport struct {
	Missing       []string
	MissingPolicy updatepolicy.Desired // what was written for each node in Missing
	RecordedOff   bool
}

// migrateAutomaticUpdatesReport brings every recognized node to a desired
// file and installs this release's scheduler units.
//
//   - The previous release's units present (its rendered service or timer):
//     its policy is in control. It is written to the nodes first and the
//     units are replaced after, so a crash between the two leaves the
//     evidence in place.
//   - No scheduler unit in either form, with this release's install marker:
//     the units were removed after this release installed them, as an older
//     release's `auto off` does after a rollback. When the effective desired
//     state is on, every node is written off newer than every existing policy.
//   - Otherwise (this release's units present, or a fresh or partial
//     install): the units are installed or confirmed first, then each node
//     without a desired file is written. Valid files are kept; on a partial
//     install a missing node is written off, older than every valid sibling,
//     so the operator's valid choice stays in control.
func migrateAutomaticUpdatesReport(deps autoUpdateDeps, legacyDelay *time.Duration) (migrationReport, error) {
	report := migrationReport{}
	if err := ensureAutomaticUnitsReplaceable(deps); err != nil {
		return report, err
	}
	targets, _, err := scanRootAutoServiceTargets(deps)
	if err != nil {
		return report, fmt.Errorf("scan node units: %w", err)
	}
	now := deps.now().UTC()
	unitsAbsent, err := automaticUnitsAbsent(deps)
	if err != nil {
		return report, err
	}
	markerPresent, err := automaticInstallMarkerPresent(deps)
	if err != nil {
		return report, err
	}
	enabled, delay, legacyInControl, err := legacyAutomaticPolicy(deps, legacyDelay)
	if err != nil {
		return report, err
	}
	var candidates []autoPolicyCandidate
	var writable []autoServiceTarget
	reasons := make(map[string]string, len(targets))
	for _, target := range targets {
		desired, reason, _ := deps.scope.ReadDesired(target.DataDir, target.UID, now)
		reasons[target.Service] = reason
		switch reason {
		case updatepolicy.ReasonValid:
			candidates = append(candidates, autoPolicyCandidate{Target: target, Desired: desired})
			writable = append(writable, target)
		case updatepolicy.ReasonMissing:
			writable = append(writable, target)
		}
	}
	effective, haveEffective := effectiveAutomaticPolicy(candidates)
	nextGeneration, newest := policyHighWater(candidates)
	switch {
	case legacyInControl:
		legacy := updatepolicy.Desired{Enabled: enabled, DelaySeconds: int64(delay / time.Second), Generation: nextGeneration, UpdatedAt: now.Unix()}
		if err := writeMigrationPolicy(deps, writable, reasons, legacy, true, now, &report); err != nil {
			return report, err
		}
		if err := installAutomaticUpdateUnits(deps); err != nil {
			return report, err
		}
	case unitsAbsent && markerPresent && haveEffective && effective.Desired.Enabled:
		off := updatepolicy.Desired{DelaySeconds: effective.Desired.DelaySeconds, Generation: nextGeneration, UpdatedAt: newerThan(newest, now)}
		if err := writeMigrationPolicy(deps, writable, reasons, off, true, now, &report); err != nil {
			return report, err
		}
		report.RecordedOff = true
		if err := installAutomaticUpdateUnits(deps); err != nil {
			return report, err
		}
	default:
		if err := installAutomaticUpdateUnits(deps); err != nil {
			return report, err
		}
		missingPolicy := updatepolicy.Desired{DelaySeconds: int64(defaultAutoUpdateDelay / time.Second), Generation: 1, UpdatedAt: now.Unix()}
		if haveEffective {
			missingPolicy = effective.Desired
			if older, ok := olderThanValid(candidates); ok && unitsAbsent {
				missingPolicy = updatepolicy.Desired{DelaySeconds: int64(defaultAutoUpdateDelay / time.Second), Generation: 1, UpdatedAt: older}
			}
		}
		if err := writeMigrationPolicy(deps, writable, reasons, missingPolicy, false, now, &report); err != nil {
			return report, err
		}
	}
	candidates, reasons = readAutomaticPolicies(deps)
	effective, ok := effectiveAutomaticPolicy(candidates)
	outcome := refusedPolicyOutcome(reasons)
	if ok && effective.Desired.Enabled {
		outcome = "waiting_delay"
	} else if ok {
		outcome = "disabled"
	}
	return report, writeAutomaticObservation(deps, effective, reasons, outcome, autoRunResult{Result: outcome, Message: "migration observed"})
}

// writeMigrationPolicy writes desired to every given node when all is set,
// and otherwise only to the nodes with no desired file. It reports each node
// that had none.
func writeMigrationPolicy(deps autoUpdateDeps, targets []autoServiceTarget, reasons map[string]string, desired updatepolicy.Desired, all bool, now time.Time, report *migrationReport) error {
	for _, target := range targets {
		missing := reasons[target.Service] == updatepolicy.ReasonMissing
		if !all && !missing {
			continue
		}
		if err := deps.scope.WriteDesired(target.DataDir, desired, target.UID, target.GID, now); err != nil {
			return fmt.Errorf("migrate desired state for %s: %w", target.Service, err)
		}
		if missing {
			report.Missing = append(report.Missing, target.Service)
			report.MissingPolicy = desired
		}
	}
	return nil
}

// policyHighWater is the next generation and the newest timestamp among the
// valid policies.
func policyHighWater(candidates []autoPolicyCandidate) (uint64, int64) {
	var generation uint64
	var newest int64
	for _, candidate := range candidates {
		generation = max(generation, candidate.Desired.Generation)
		newest = max(newest, candidate.Desired.UpdatedAt)
	}
	if generation < updatepolicy.MaxGeneration {
		generation++
	}
	return generation, newest
}

// newerThan is a timestamp after newest that the reader still accepts (at
// most five minutes ahead of now).
func newerThan(newest int64, now time.Time) int64 {
	return min(max(now.Unix(), newest+1), now.Unix()+300)
}

// olderThanValid is a timestamp strictly older than every valid policy, so a
// file written with it never becomes the newest, effective policy. There is
// none when the oldest valid policy is dated zero, since the reader refuses
// a negative timestamp.
func olderThanValid(candidates []autoPolicyCandidate) (int64, bool) {
	oldest := candidates[0].Desired.UpdatedAt
	for _, candidate := range candidates[1:] {
		oldest = min(oldest, candidate.Desired.UpdatedAt)
	}
	if oldest <= 0 {
		return 0, false
	}
	return oldest - 1, true
}

// missingDesiredMessage names the nodes that had no desired state and the
// policy written for them, which is on when an earlier release's on was kept.
func missingDesiredMessage(services []string, written updatepolicy.Desired) string {
	state := "off"
	if written.Enabled {
		state = "on with a " + formatAutoDelay(time.Duration(written.DelaySeconds)*time.Second) + " release delay"
	}
	return "nodes with no desired state were written as " + state + ": " + strings.Join(services, ", ")
}

// legacyAutomaticPolicy reports the previous release's policy and whether it
// was in control. It is in control only when its rendered service or timer is
// actually present.
func legacyAutomaticPolicy(deps autoUpdateDeps, override *time.Duration) (bool, time.Duration, bool, error) {
	if override != nil {
		return true, *override, true, nil
	}
	service, timer, err := inspectAutomaticUnits(deps)
	if err != nil {
		return false, 0, false, err
	}
	serviceRaw, timerRaw := service.fileRaw(), timer.fileRaw()
	if serviceRaw != nil && currentAutoServiceShape(serviceRaw) {
		return false, defaultAutoUpdateDelay, false, nil
	}
	delay, legacyService := legacyServiceDelay(serviceRaw)
	legacyTimer := timerRaw != nil && string(timerRaw) == renderAutoTimer()
	if !legacyService && !legacyTimer {
		return false, defaultAutoUpdateDelay, false, nil
	}
	if !legacyService {
		return false, defaultAutoUpdateDelay, false, nil
	}
	return legacyTimer && timer.info.UnitFileState == "enabled", delay, true, nil
}

func legacyServiceDelay(raw []byte) (time.Duration, bool) {
	match := serviceDelayPattern.FindSubmatch(raw)
	if len(match) == 2 {
		if parsed, err := time.ParseDuration(string(match[1])); err == nil && validateAutoDelay(parsed) == nil {
			if string(raw) == strings.Replace(renderAutoService(), "upgrade auto run --policy=desired", "upgrade auto run --delay "+formatAutoDelay(parsed), 1) {
				return parsed, true
			}
		}
	}
	return defaultAutoUpdateDelay, false
}

func currentAutoServiceShape(raw []byte) bool {
	return string(raw) == renderAutoService()
}
