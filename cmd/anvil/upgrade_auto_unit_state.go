package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// effectiveUnitState is root's view of a scheduler unit as systemd runs it:
// the trusted main file in the managed directory, run with the values that
// file names. A drop-in is accepted when the relied-on values still match.
type effectiveUnitState int

const (
	effectiveUnitMissing   effectiveUnitState = iota // no file, and systemd runs nothing for it
	effectiveUnitTrusted                             // the trusted file, run with the values it names
	effectiveUnitStale                               // the trusted file, which systemd has not loaded as it is on disk
	effectiveUnitDiffers                             // the trusted file, run with a different relied-on value
	effectiveUnitUntrusted                           // anything else
)

type inspectedUnit struct {
	info    effectiveUnit
	raw     []byte
	state   effectiveUnitState
	differs string // the relied-on property that differs, for effectiveUnitDiffers
}

var errAutomaticUnitQuery = errors.New("systemd could not report the automatic-update units")

func automaticUnitQueryError(err error) error {
	var incomplete *incompleteUnitPropertyError
	if errors.As(err, &incomplete) {
		return fmt.Errorf("%w: missing %s", errAutomaticUnitQuery, incomplete.property)
	}
	return errAutomaticUnitQuery
}

func inspectEffectiveUnit(deps autoUpdateDeps, name string) (inspectedUnit, error) {
	info, err := deps.unitInfo(name)
	if err != nil {
		return inspectedUnit{state: effectiveUnitUntrusted}, err
	}
	unit := inspectedUnit{info: info, state: effectiveUnitUntrusted}
	expected := filepath.Join(deps.paths.systemdDir, name)
	_, statErr := os.Lstat(expected)
	if os.IsNotExist(statErr) {
		notLoaded := info.FragmentPath == "" && info.LoadState == "not-found"
		removedSinceLoad := info.FragmentPath == expected && info.NeedDaemonReload == "yes"
		if notLoaded {
			unit.state = effectiveUnitMissing
		} else if removedSinceLoad {
			unit.state = effectiveUnitStale
		}
		return unit, nil
	}
	if info.FragmentPath != "" && info.FragmentPath != expected {
		return unit, nil
	}
	raw, trusted := readTrustedUnit(expected, deps.scope.UID)
	if !trusted {
		return unit, nil
	}
	unit.raw = raw
	switch {
	case info.LoadState == "loaded" && info.FragmentPath == expected && info.NeedDaemonReload == "no":
		unit.state = effectiveUnitTrusted
		if property := schedulerValuesDiffer(name, raw, info); property != "" {
			unit.state, unit.differs = effectiveUnitDiffers, property
		}
	case info.LoadState == "loaded" && info.FragmentPath == expected && info.NeedDaemonReload == "yes":
		unit.state = effectiveUnitStale
	case info.LoadState == "not-found" && info.FragmentPath == "":
		unit.state = effectiveUnitStale
	}
	if unit.state == effectiveUnitTrusted {
		dropIns := strings.Fields(info.DropInPaths)
		files, dirs, filesOK := fingerprintNodeUnit(deps.paths.systemdDir, name, expected, dropIns, deps.scope.UID, -1)
		after, afterErr := deps.unitInfo(name)
		if afterErr != nil {
			unit.state, unit.differs = effectiveUnitDiffers, nodeReasonRecheck
			return unit, nil
		}
		if property := effectiveUnitDifference(info, after); property != "" {
			unit.state, unit.differs = effectiveUnitDiffers, property
			return unit, nil
		}
		afterDropIns := strings.Fields(after.DropInPaths)
		afterFiles, afterDirs, afterOK := fingerprintNodeUnit(deps.paths.systemdDir, name, expected, afterDropIns, deps.scope.UID, -1)
		if !filesOK || !afterOK || !dropInPathsMatchSnapshot(dropIns, dirs) || !dropInPathsMatchSnapshot(afterDropIns, afterDirs) ||
			!slices.Equal(files, afterFiles) || !dropInSnapshotsEqual(dirs, afterDirs) {
			unit.state, unit.differs = effectiveUnitDiffers, nodeReasonRecheck
		}
	}
	return unit, nil
}

// schedulerValuesDiffer compares what systemd runs with what a file this
// release or the previous one rendered names: the service runs as root with
// exactly the rendered command, and the timer starts that service hourly and
// on no other schedule. Content no release of ours wrote is judged elsewhere.
func schedulerValuesDiffer(name string, raw []byte, info effectiveUnit) string {
	switch name {
	case autoServiceName:
		if _, legacy := legacyServiceDelay(raw); !currentAutoServiceShape(raw) && !legacy {
			return ""
		}
		var commands []execCommand
		for _, value := range unitValues(raw, "ExecStart=") {
			command, ok := parseExecCommand(value)
			if !ok {
				return "ExecStart"
			}
			commands = append(commands, command)
		}
		switch {
		case strings.TrimSpace(info.User) != "":
			return "User"
		case strings.TrimSpace(info.Group) != "":
			return "Group"
		case strings.TrimSpace(info.DynamicUser) != "no":
			return "DynamicUser"
		case strings.TrimSpace(info.SupplementaryGroups) != "":
			return "SupplementaryGroups"
		case strings.TrimSpace(info.WorkingDirectory) != "":
			return "WorkingDirectory"
		case strings.TrimSpace(info.ProtectSystem) != "no":
			return "ProtectSystem"
		case !schedulerTighteningAllowed(info.ProtectHome):
			return "ProtectHome"
		case !schedulerTighteningAllowed(info.NoNewPrivileges):
			return "NoNewPrivileges"
		case !schedulerTighteningAllowed(info.PrivateTmp):
			return "PrivateTmp"
		case strings.TrimSpace(info.AmbientCapabilities) != "":
			return "AmbientCapabilities"
		// A bounding set only removes authority from a root service.
		case !execEntriesMatch(info.ExecStart, info.ExecStartEx, commands):
			return "ExecStart"
		case len(info.ExecStartPre) != 0:
			return "ExecStartPre"
		case len(info.ExecStartPost) != 0:
			return "ExecStartPost"
		case len(info.EnvironmentFiles) != 0:
			return "EnvironmentFiles"
		case strings.TrimSpace(info.StateDirectory) != "":
			return "StateDirectory"
		case strings.TrimSpace(info.ExtensionDirectories) != "":
			return "ExtensionDirectories"
		case strings.TrimSpace(info.ReadWritePaths) != "":
			return "ReadWritePaths"
		}
		for _, property := range effectiveNodeMountProperties {
			if strings.TrimSpace(info.Mounts[property]) != "" {
				return property
			}
		}
	case autoTimerName:
		if string(raw) != renderAutoTimer() {
			return ""
		}
		switch {
		case info.Unit != autoServiceName:
			return "Unit"
		case len(info.TimersCalendar) != 1 || !strings.HasPrefix(info.TimersCalendar[0], hourlyCalendarPrefix) ||
			strings.Count(info.TimersCalendar[0], "OnCalendar=") != 1:
			return "TimersCalendar"
		case len(info.TimersMonotonic) != 0:
			return "TimersMonotonic"
		}
	}
	return ""
}

func schedulerTighteningAllowed(value string) bool {
	value = strings.TrimSpace(value)
	return value == "no" || value == "yes"
}

// hourlyCalendarPrefix is how systemd prints the rendered OnCalendar=hourly.
const hourlyCalendarPrefix = "{ OnCalendar=*-*-* *:00:00 ; next_elapse="

func (unit inspectedUnit) fileRaw() []byte {
	if unit.state == effectiveUnitTrusted || unit.state == effectiveUnitStale {
		return unit.raw
	}
	return nil
}

func automaticUnitDiffersMessage(name string, unit inspectedUnit) string {
	message := fmt.Sprintf("%s: systemd runs it with a different %s than the unit file", name, unit.differs)
	if dropIns := strings.Fields(unit.info.DropInPaths); len(dropIns) != 0 {
		message += " (drop-ins: " + strings.Join(dropIns, ", ") + ")"
	}
	return message
}

func automaticUnitUntrustedMessage(name string) string {
	return fmt.Sprintf("%s is not the root-owned unit file in the managed directory", name)
}

func automaticUnitForeignMessage(name string) string {
	return fmt.Sprintf("%s was not written by this release or the previous one", name)
}

const automaticUnitsNotInstalledMessage = "automatic-update timer is not installed and enabled"

func inspectAutomaticUnits(deps autoUpdateDeps) (inspectedUnit, inspectedUnit, error) {
	service, err := inspectEffectiveUnit(deps, autoServiceName)
	if err != nil {
		return service, inspectedUnit{}, automaticUnitQueryError(err)
	}
	timer, err := inspectEffectiveUnit(deps, autoTimerName)
	if err != nil {
		return service, timer, automaticUnitQueryError(err)
	}
	return service, timer, nil
}

// automaticUnitsCondition reports whether the scheduler units are exactly the
// ones this release renders, loaded, run with the rendered values, and
// enabled, with a fixed message if not.
func automaticUnitsCondition(deps autoUpdateDeps) (bool, string, error) {
	service, timer, err := inspectAutomaticUnits(deps)
	if err != nil {
		return false, err.Error(), err
	}
	if message := automaticUnitTrustMessage(autoServiceName, service); message != "" {
		return false, message, nil
	}
	if message := automaticUnitTrustMessage(autoTimerName, timer); message != "" {
		return false, message, nil
	}
	healthy := service.state == effectiveUnitTrusted && timer.state == effectiveUnitTrusted &&
		string(service.raw) == renderAutoService() && string(timer.raw) == renderAutoTimer() &&
		timer.info.UnitFileState == "enabled"
	return healthy, unhealthyMessage(healthy, automaticUnitsNotInstalledMessage), nil
}

func automaticUnitsHealthy(deps autoUpdateDeps) (bool, error) {
	healthy, _, err := automaticUnitsCondition(deps)
	return healthy, err
}

func automaticSchedulerActive(ctx context.Context, deps autoUpdateDeps) bool {
	if ctx.Err() != nil || deps.timerState == nil || deps.unitInfo == nil {
		return false
	}
	if healthy, _ := automaticUnitsHealthy(deps); !healthy {
		return false
	}
	state, err := deps.timerState(ctx)
	return err == nil && ctx.Err() == nil && strings.TrimSpace(state) == "active"
}

func automaticUnitTrustMessage(name string, unit inspectedUnit) string {
	switch unit.state {
	case effectiveUnitStale:
		if unit.info.NeedDaemonReload == "yes" {
			return fmt.Sprintf("%s: the unit changed on disk since systemd loaded it; run 'sudo systemctl daemon-reload'", name)
		}
	case effectiveUnitDiffers:
		return automaticUnitDiffersMessage(name, unit)
	case effectiveUnitUntrusted:
		return automaticUnitUntrustedMessage(name)
	}
	return ""
}

// ensureAutomaticUnitsReplaceable refuses before root writes anything when
// systemd runs a scheduler unit with values its file does not name, the unit
// is not the trusted file, or the file holds content no release of ours
// wrote.
func ensureAutomaticUnitsReplaceable(deps autoUpdateDeps) error {
	service, timer, err := inspectAutomaticUnits(deps)
	if err != nil {
		return err
	}
	return automaticUnitsReplaceable(service, timer)
}

func automaticUnitsReplaceable(service, timer inspectedUnit) error {
	if message := automaticUnitTrustMessage(autoServiceName, service); message != "" {
		return errors.New(message)
	}
	if message := automaticUnitTrustMessage(autoTimerName, timer); message != "" {
		return errors.New(message)
	}
	if raw := service.fileRaw(); raw != nil && !currentAutoServiceShape(raw) {
		if _, legacy := legacyServiceDelay(raw); !legacy {
			return errors.New(automaticUnitForeignMessage(autoServiceName))
		}
	}
	if raw := timer.fileRaw(); raw != nil && string(raw) != renderAutoTimer() {
		return errors.New(automaticUnitForeignMessage(autoTimerName))
	}
	return nil
}

func automaticUnitsAbsent(deps autoUpdateDeps) (bool, error) {
	service, timer, err := inspectAutomaticUnits(deps)
	if err != nil {
		return false, err
	}
	return service.state == effectiveUnitMissing && timer.state == effectiveUnitMissing, nil
}
