package main

import (
	"errors"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/BSVanon/Anvil/internal/updatepolicy"
)

type autoServiceTarget struct {
	Service    string
	DataDir    string
	ConfigPath string
	User       string
	UID        int
	GID        int
}

func autoServiceTargetFromValues(service, userValue, dataDirValue string, lookup func(string) (int, int, error)) (autoServiceTarget, bool) {
	fields := strings.Fields(dataDirValue)
	if len(fields) != 1 {
		return autoServiceTarget{}, false
	}
	dataDir := fields[0]
	if unquoted, unquoteErr := strconv.Unquote(dataDir); unquoteErr == nil {
		dataDir = unquoted
	}
	if !filepath.IsAbs(dataDir) || filepath.Clean(dataDir) != dataDir {
		return autoServiceTarget{}, false
	}
	userValue = strings.TrimSpace(userValue)
	if lookup == nil {
		lookup = lookupUnitUser
	}
	uid, gid, lookupErr := lookup(userValue)
	if lookupErr != nil {
		return autoServiceTarget{}, false
	}
	return autoServiceTarget{Service: service, DataDir: dataDir, User: userValue, UID: uid, GID: gid}, true
}

func unitValues(raw []byte, prefix string) []string {
	var values []string
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, prefix) {
			values = append(values, strings.TrimSpace(strings.TrimPrefix(line, prefix)))
		}
	}
	return values
}

func lookupUnitUser(name string) (int, int, error) {
	if name == "" || name == "root" {
		return 0, 0, errors.New("daemon unit user is missing or privileged")
	}
	var account *user.User
	var err error
	if numeric, parseErr := strconv.Atoi(name); parseErr == nil {
		if numeric == 0 {
			return 0, 0, errors.New("daemon unit user is privileged")
		}
		account, err = user.LookupId(name)
	} else {
		account, err = user.Lookup(name)
	}
	if err != nil {
		return 0, 0, err
	}
	uid, err := strconv.Atoi(account.Uid)
	if err != nil {
		return 0, 0, err
	}
	gid, err := strconv.Atoi(account.Gid)
	if err != nil {
		return 0, 0, err
	}
	return uid, gid, nil
}

func writePolicyToTargets(targets []autoServiceTarget, enabled bool, delay time.Duration, now time.Time, scope updatepolicy.RootScope) (updatepolicy.Desired, error) {
	if len(targets) == 0 {
		return updatepolicy.Desired{}, errors.New("no recognized anvil service units")
	}
	var generation uint64
	for _, target := range targets {
		desired, reason, _ := scope.ReadDesired(target.DataDir, target.UID, now)
		if reason == updatepolicy.ReasonValid && desired.Generation > generation {
			generation = desired.Generation
		}
	}
	if generation < updatepolicy.MaxGeneration {
		generation++
	}
	desired := updatepolicy.Desired{Enabled: enabled, DelaySeconds: int64(delay / time.Second), Generation: generation, UpdatedAt: now.Unix()}
	for _, target := range targets {
		if err := scope.WriteDesired(target.DataDir, desired, target.UID, target.GID, now); err != nil {
			return updatepolicy.Desired{}, fmt.Errorf("write desired state for %s: %w", target.Service, err)
		}
	}
	return desired, nil
}

// installAutomaticUpdateUnits installs or confirms the scheduler units. The
// timer is enabled only after systemd reports it runs both units with the
// rendered values; otherwise the earlier files are put back, or the new ones
// removed when there were none.
func installAutomaticUpdateUnits(deps autoUpdateDeps) error {
	service, timer, err := inspectAutomaticUnits(deps)
	if err != nil {
		return err
	}
	if err := automaticUnitsReplaceable(service, timer); err != nil {
		return err
	}
	servicePath, timerPath := filepath.Join(deps.paths.systemdDir, autoServiceName), filepath.Join(deps.paths.systemdDir, autoTimerName)
	if string(service.fileRaw()) != renderAutoService() {
		if err := writeAutoUnit(servicePath, renderAutoService(), deps.owner); err != nil {
			return err
		}
	}
	if string(timer.fileRaw()) != renderAutoTimer() {
		if err := writeAutoUnit(timerPath, renderAutoTimer(), deps.owner); err != nil {
			restoreAutomaticUnits(deps, []string{servicePath, timerPath}, []inspectedUnit{service, timer})
			return err
		}
	}
	if _, err := deps.systemctl("daemon-reload"); err != nil {
		return fmt.Errorf("systemctl daemon-reload: %w", err)
	}
	if err := automaticUnitsRunAsRendered(deps); err != nil {
		restoreAutomaticUnits(deps, []string{servicePath, timerPath}, []inspectedUnit{service, timer})
		return err
	}
	if _, err := deps.systemctl("enable", "--now", autoTimerName); err != nil {
		return fmt.Errorf("enable automatic-update timer: %w", err)
	}
	healthy, message, err := automaticUnitsCondition(deps)
	if err != nil || !healthy {
		return errors.New(message)
	}
	if err := deps.scope.WriteRootFile(automaticInstallMarkerPath(deps), []byte(automaticInstallMarkerContents), 0644); err != nil {
		return fmt.Errorf("write automatic-update install marker: %w", err)
	}
	return nil
}

// automaticUnitsRunAsRendered is the check after a daemon-reload: systemd
// loads both rendered files and runs them with the values they name.
func automaticUnitsRunAsRendered(deps autoUpdateDeps) error {
	service, timer, err := inspectAutomaticUnits(deps)
	if err != nil {
		return err
	}
	for _, unit := range []struct {
		name     string
		unit     inspectedUnit
		rendered string
	}{{autoServiceName, service, renderAutoService()}, {autoTimerName, timer, renderAutoTimer()}} {
		if message := automaticUnitTrustMessage(unit.name, unit.unit); message != "" {
			return errors.New(message)
		}
		if unit.unit.state != effectiveUnitTrusted || string(unit.unit.raw) != unit.rendered {
			return fmt.Errorf("%s did not load as written", unit.name)
		}
	}
	return nil
}

func restoreAutomaticUnits(deps autoUpdateDeps, paths []string, before []inspectedUnit) {
	for index, path := range paths {
		if raw := before[index].fileRaw(); raw != nil {
			_ = writeAutoUnit(path, string(raw), deps.owner)
		} else if before[index].state == effectiveUnitMissing {
			_ = os.Remove(path)
		}
	}
	_, _ = deps.systemctl("daemon-reload")
}

// deployAutoUpdateDeps and deployRootDoctorDeps are the probes the deploy's
// automatic-update step runs with; tests replace them.
var (
	deployAutoUpdateDeps = productionAutoUpdateDeps
	deployRootDoctorDeps = productionRootDoctorDepsWith
)

var deployAutoUpdateConfigureLocked = func(plans []deployPlan, enabled bool) error {
	deps := deployAutoUpdateDeps()
	reportDoctorObserveUnits(installDoctorObserveUnitsAndObserve(deployRootDoctorDeps(deps), time.Now()))
	return configureDeployAutomaticUpdatesWith(deps, plans, enabled)
}

// configureDeployAutomaticUpdatesWith installs or confirms the scheduler
// units before it writes any policy, then writes the choice to every planned
// node root recognizes and reports each planned node it does not. When the
// units are refused, an off choice is still recorded, as `auto off` does: it
// can only stop updates, and it keeps a refused but running scheduler from
// acting on an earlier on.
func configureDeployAutomaticUpdatesWith(deps autoUpdateDeps, plans []deployPlan, enabled bool) error {
	if err := installAutomaticUpdateUnits(deps); err != nil {
		if !enabled {
			_ = writeDeployPolicy(deps, plans, false)
		}
		return err
	}
	return writeDeployPolicy(deps, plans, enabled)
}

func writeDeployPolicy(deps autoUpdateDeps, plans []deployPlan, enabled bool) error {
	judgments, err := judgeNodeUnits(deps)
	if err != nil {
		return err
	}
	wantedDirs, wantedServices := make(map[string]bool, len(plans)), make(map[string]bool, len(plans))
	for _, plan := range plans {
		wantedDirs[plan.dataDir] = true
		wantedServices[strings.TrimSuffix(filepath.Base(plan.unitPath), ".service")] = true
	}
	var selected []autoServiceTarget
	for _, judgment := range judgments {
		switch {
		case judgment.Reason == "" && wantedDirs[judgment.Target.DataDir]:
			selected = append(selected, judgment.Target)
		case judgment.Reason != "" && wantedServices[judgment.Service]:
			fmt.Fprintf(os.Stderr, "automatic updates: %s is not recognized: %s\n", judgment.Service, nodeReasonMessage(judgment.Reason))
		}
	}
	_, err = writePolicyToTargets(selected, enabled, defaultAutoUpdateDelay, deps.now().UTC(), deps.scope)
	return err
}

func configureDeployAutomaticUpdates(plans []deployPlan, enabled, dryRun bool) {
	if dryRun {
		return
	}
	if err := deployAutoUpdateConfigureLocked(plans, enabled); err != nil {
		fatal("configure automatic updates: " + err.Error())
	}
}
