package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/migrationmarker"
)

const upgradeHealthPollInterval = 2 * time.Second

type upgradeServiceControl struct {
	start func(string) error
	stop  func(string) error
}

type upgradeClock struct {
	now   func() time.Time
	sleep func(time.Duration)
}

type upgradeHealthDeps struct {
	probe   func(string, string) error
	service upgradeServiceControl
	clock   upgradeClock
}

type upgradeRestartPlan struct {
	services         []string
	endpoints        map[string]string
	markerPaths      map[string]string
	destination      string
	backup           string
	backupAvailable  bool
	migrationRan     bool
	automatic        bool
	timeout          time.Duration
	targetVersion    string
	previousVersion  string
	mutationBoundary func(string)
	// uncheckedIsWarning lets a manual upgrade restart a unit that has no
	// readable health configuration; the caller reports it as not checked
	// and the upgrade as partial. Automatic updates leave it false.
	uncheckedIsWarning bool
}

type serviceHealthFailure struct {
	unit   string
	reason string
}

type migrationMarkerChange struct {
	unit  string
	lines []string
	err   error
}

// cleanRollbackError reports the one post-install failure that is safe for an
// automatic updater to remember and skip: the previous binary is back in place
// and its services passed their health checks. Error preserves the old text.
type cleanRollbackError struct{ message string }

func (e *cleanRollbackError) Error() string { return e.message }

func productionUpgradeHealthDeps() upgradeHealthDeps {
	return upgradeHealthDeps{
		probe: probeUpgradeStatus,
		service: upgradeServiceControl{
			start: func(unit string) error { return runSystemctl("start", unit) },
			stop:  func(unit string) error { return runSystemctl("stop", unit) },
		},
		clock: upgradeClock{now: time.Now, sleep: time.Sleep},
	}
}

// serviceHealthEndpoints resolves each restarted unit's local /status endpoint
// and migration marker from one config load. A missing or unreadable config is
// returned as a per-unit error so the caller can report the unit as not checked.
func serviceHealthEndpoints(systemdDir string, services []string) (map[string]string, map[string]string, map[string]error) {
	paths := extractServiceConfigs(systemdDir, services)
	endpoints := make(map[string]string, len(paths))
	markers := make(map[string]string, len(paths))
	failures := make(map[string]error)
	for _, unit := range services {
		path, ok := paths[unit]
		if !ok {
			failures[unit] = fmt.Errorf("config path not found in unit")
			continue
		}
		cfg, err := config.Load(path)
		if err != nil {
			failures[unit] = fmt.Errorf("read %s: %w", path, err)
			continue
		}
		endpoints[unit] = fmt.Sprintf("http://127.0.0.1%s/status", normalizePort(cfg.Node.APIListen))
		markers[unit] = filepath.Join(cfg.Node.DataDir, migrationmarker.FileName)
	}
	return endpoints, markers, failures
}

func probeUpgradeStatus(url, expected string) error {
	client := probeHTTP(url, 5*time.Second)
	return probeUpgradeStatusWithClient(client, url, expected)
}

func probeUpgradeStatusWithClient(client *http.Client, url, expected string) error {
	resp, err := client.Get(url)
	if err != nil {
		return fmt.Errorf("GET %s: %w", url, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("GET %s returned %s", url, resp.Status)
	}
	var status struct {
		Version string `json:"version"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&status); err != nil {
		return fmt.Errorf("GET %s returned invalid status JSON: %w", url, err)
	}
	running := strings.TrimPrefix(status.Version, "v")
	want := strings.TrimPrefix(expected, "v")
	if running == "" || running != want {
		return &upgradeStatusVersionError{url: url, reported: status.Version, expected: expected}
	}
	return nil
}

// restartServicesWithHealth starts only the units supplied in the plan and
// requires every configured endpoint to answer before accepting the upgrade.
// Any health failure restores the backup unless a data migration has run, a
// restarted daemon appended to its migration marker, or the pre-start marker
// snapshot could not be read.
func restartServicesWithHealth(plan upgradeRestartPlan, deps upgradeHealthDeps) error {
	markerSnapshots, markerSnapshotErr := snapshotMigrationMarkers(plan.services, plan.markerPaths)
	failures := startAndCheckUpgradeServices(plan.services, plan.endpoints, plan.timeout, plan.targetVersion, plan.uncheckedIsWarning, plan.mutationBoundary, deps, plan.automatic)
	if len(failures) == 0 {
		return nil
	}

	failedUnits := healthFailureUnits(failures)
	failureDetail := formatHealthFailures(failures, plan.automatic)
	if markerSnapshotErr != nil {
		if plan.automatic {
			return newUpgradeDiagnosticError(failureDetail+"; "+upgradeDiagnostic("rollback withheld because a migration marker could not be read before restart; inspect the affected services before manual repair", markerSnapshotErr), markerSnapshotErr)
		}
		return fmt.Errorf("upgrade health check failed: %s\n"+
			"automatic rollback was not attempted because a migration marker could not be read before services started, so a startup migration cannot be ruled out: %v\n"+
			"manual intervention required for units: %s\n"+
			"inspect logs: sudo journalctl %s\n"+
			"after correcting the failure, restart: sudo systemctl restart %s",
			failureDetail, markerSnapshotErr, strings.Join(failedUnits, ", "), journalUnitArgs(failedUnits), strings.Join(failedUnits, " "))
	}
	markerChanges := changedMigrationMarkers(plan.services, plan.markerPaths, markerSnapshots)
	if plan.migrationRan || len(markerChanges) > 0 {
		if plan.automatic {
			return &upgradeDiagnosticError{message: failureDetail + "; rollback withheld because data migration started or a migration marker changed or became unreadable; keep the new binary and inspect the affected services"}
		}
		reason := "a data migration ran during this upgrade"
		markerDetail := ""
		if len(markerChanges) > 0 {
			reason = "a restarted daemon began a data migration"
			markerDetail = "\nnew migration marker lines:\n" + formatMigrationMarkerChanges(markerChanges)
		}
		return fmt.Errorf("upgrade health check failed: %s\n"+
			"automatic rollback was not attempted because %s; an older binary may not read the migrated data%s\n"+
			"manual intervention required for units: %s\n"+
			"inspect logs: sudo journalctl %s\n"+
			"after correcting the failure, restart: sudo systemctl restart %s",
			failureDetail, reason, markerDetail, strings.Join(failedUnits, ", "), journalUnitArgs(failedUnits), strings.Join(failedUnits, " "))
	}
	if !plan.backupAvailable {
		if plan.automatic {
			return &upgradeDiagnosticError{message: failureDetail + "; no previous binary backup is available; inspect the affected services and repair manually"}
		}
		return fmt.Errorf("upgrade health check failed: %s\n"+
			"automatic rollback was not possible because no previous binary backup is available\n"+
			"manual intervention required for units: %s",
			failureDetail, strings.Join(failedUnits, ", "))
	}

	stopFailures := make(map[string]error)
	for _, unit := range plan.services {
		if err := deps.service.stop(unit); err != nil {
			stopFailures[unit] = err
		}
		noteUpgradeMutation(plan.mutationBoundary, "rollback_service_stop:"+unit)
	}
	if err := os.Rename(plan.backup, plan.destination); err != nil {
		if plan.automatic {
			return newUpgradeDiagnosticError(failureDetail+"; "+upgradeDiagnostic("rollback could not restore the previous binary; manual repair required", err), err)
		}
		return fmt.Errorf("upgrade health check failed: %s\n"+
			"automatic rollback could not restore the previous binary: %v\n"+
			"manual intervention required for units: %s",
			failureDetail, err, strings.Join(failedUnits, ", "))
	}
	noteUpgradeMutation(plan.mutationBoundary, "rollback_binary_restored")

	rollbackFailures := startAndCheckUpgradeServices(plan.services, plan.endpoints, plan.timeout, plan.previousVersion, plan.uncheckedIsWarning, plan.mutationBoundary, deps, plan.automatic)
	for _, unit := range plan.services {
		if err, ok := stopFailures[unit]; ok {
			rollbackFailures = append(rollbackFailures, serviceHealthFailure{
				unit: unit, reason: healthErrorDetail(plan.automatic, "could not stop upgraded service before rollback", err),
			})
		}
	}
	if len(rollbackFailures) > 0 {
		if plan.automatic {
			return &upgradeDiagnosticError{message: failureDetail + "; previous binary restored but its services also failed checks: " + formatHealthFailures(rollbackFailures, true) + "; inspect the affected services and repair manually"}
		}
		rollbackUnits := healthFailureUnits(rollbackFailures)
		return fmt.Errorf("upgrade rolled back because health checks failed: %s\n"+
			"the previous binary was restored, but it also failed health checks: %s\n"+
			"manual intervention required for units: %s\n"+
			"inspect logs: sudo journalctl %s",
			failureDetail, formatHealthFailures(rollbackFailures, false), strings.Join(rollbackUnits, ", "), journalUnitArgs(rollbackUnits))
	}

	if plan.automatic {
		message := failureDetail + "; previous binary restored and services healthy"
		return newUpgradeDiagnosticError(message, &cleanRollbackError{message: message})
	}
	return &cleanRollbackError{message: fmt.Sprintf("upgrade rolled back because health checks failed: %s\n"+
		"the previous binary was restored and the restarted services are healthy",
		failureDetail)}
}

func snapshotMigrationMarkers(services []string, paths map[string]string) (map[string][]byte, error) {
	snapshots := make(map[string][]byte, len(paths))
	for _, unit := range services {
		path, ok := paths[unit]
		if !ok {
			continue
		}
		raw, err := readMigrationMarker(path)
		if err != nil {
			return nil, fmt.Errorf("snapshot migration marker for %s: %w", unit, err)
		}
		snapshots[unit] = raw
	}
	return snapshots, nil
}

func changedMigrationMarkers(services []string, paths map[string]string, before map[string][]byte) []migrationMarkerChange {
	var changes []migrationMarkerChange
	for _, unit := range services {
		path, ok := paths[unit]
		if !ok {
			continue
		}
		after, err := readMigrationMarker(path)
		if err != nil {
			changes = append(changes, migrationMarkerChange{unit: unit, err: err})
			continue
		}
		if bytes.Equal(before[unit], after) {
			continue
		}
		delta := after
		if bytes.HasPrefix(after, before[unit]) {
			delta = after[len(before[unit]):]
		}
		lines := strings.Split(strings.TrimSpace(string(delta)), "\n")
		if len(lines) == 1 && lines[0] == "" {
			lines[0] = "(marker was removed or emptied)"
		}
		changes = append(changes, migrationMarkerChange{unit: unit, lines: lines})
	}
	return changes
}

func readMigrationMarker(path string) ([]byte, error) {
	raw, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	return raw, err
}

func formatMigrationMarkerChanges(changes []migrationMarkerChange) string {
	var lines []string
	for _, change := range changes {
		if change.err != nil {
			lines = append(lines, fmt.Sprintf("  %s: marker could not be read after restart: %v", change.unit, change.err))
			continue
		}
		for _, line := range change.lines {
			lines = append(lines, fmt.Sprintf("  %s: %s", change.unit, line))
		}
	}
	return strings.Join(lines, "\n")
}

func startAndCheckUpgradeServices(services []string, endpoints map[string]string, timeout time.Duration, expectedVersion string, uncheckedIsWarning bool, boundary func(string), deps upgradeHealthDeps, automatic bool) []serviceHealthFailure {
	startFailures := make(map[string]error)
	for _, unit := range services {
		if err := deps.service.start(unit); err != nil {
			startFailures[unit] = err
		}
		noteUpgradeMutation(boundary, "service_start:"+unit)
	}

	probeFailures := waitForUpgradeHealth(services, endpoints, timeout, expectedVersion, deps.probe, deps.clock)
	failures := make([]serviceHealthFailure, 0, len(probeFailures)+len(startFailures))
	for _, unit := range services {
		if err, failed := probeFailures[unit]; failed {
			reason := err.Error()
			if automatic {
				reason = upgradeHealthProbeDiagnostic(err)
			}
			if startErr, startFailed := startFailures[unit]; startFailed {
				reason = healthErrorDetail(automatic, "systemctl start failed", startErr) + "; " + reason
			}
			failures = append(failures, serviceHealthFailure{unit: unit, reason: reason})
			continue
		}
		if _, checked := endpoints[unit]; checked {
			continue
		}
		if _, startFailed := startFailures[unit]; !startFailed && uncheckedIsWarning {
			continue
		}
		reason := "not checked: health configuration unavailable"
		if err, failed := startFailures[unit]; failed {
			reason = healthErrorDetail(automatic, "systemctl start failed", err) + "; " + reason
		}
		failures = append(failures, serviceHealthFailure{unit: unit, reason: reason})
	}
	return failures
}

func waitForUpgradeHealth(services []string, endpoints map[string]string, timeout time.Duration, expectedVersion string, probe func(string, string) error, clock upgradeClock) map[string]error {
	pending := make(map[string]bool, len(endpoints))
	lastFailure := make(map[string]error, len(endpoints))
	for _, unit := range services {
		if _, ok := endpoints[unit]; ok {
			pending[unit] = true
		}
	}
	deadline := clock.now().Add(timeout)
	for len(pending) > 0 {
		for _, unit := range services {
			if !pending[unit] {
				continue
			}
			if err := probe(endpoints[unit], expectedVersion); err != nil {
				lastFailure[unit] = err
			} else {
				delete(pending, unit)
				delete(lastFailure, unit)
			}
		}
		if len(pending) == 0 || !clock.now().Before(deadline) {
			break
		}
		delay := upgradeHealthPollInterval
		if remaining := deadline.Sub(clock.now()); remaining < delay {
			delay = remaining
		}
		clock.sleep(delay)
	}
	for unit := range pending {
		lastFailure[unit] = fmt.Errorf("did not answer with HTTP 200 within %v: %w", timeout, lastFailure[unit])
	}
	return lastFailure
}

func healthFailureUnits(failures []serviceHealthFailure) []string {
	seen := make(map[string]bool)
	units := make([]string, 0, len(failures))
	for _, failure := range failures {
		if !seen[failure.unit] {
			seen[failure.unit] = true
			units = append(units, failure.unit)
		}
	}
	return units
}

func journalUnitArgs(units []string) string {
	parts := make([]string, 0, len(units)*2)
	for _, unit := range units {
		parts = append(parts, "-u", unit)
	}
	return strings.Join(parts, " ")
}
