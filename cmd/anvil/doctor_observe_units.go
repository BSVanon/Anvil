package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// The doctor observation units. The names use an underscore, as the
// automatic-update units do, so no anvil-*.service enumeration (node
// judgment, upgrade restarts, unit rewrites, orphan scans) takes the service
// for a node: its ExecStart runs the anvil binary.
const (
	doctorObserveServiceName = "anvil_doctor_observe.service"
	doctorObserveTimerName   = "anvil_doctor_observe.timer"
	doctorObserveCommand     = "/usr/local/bin/anvil doctor --write-root-observation"
	// doctorObserveMarker is the first line of both unit files. A unit with
	// it is anvil's own, so a release replaces it even when an earlier or a
	// later release wrote different text; one without it is refused.
	doctorObserveMarker = "# Managed by anvil (doctor observation). Do not edit.\n"
)

// renderDoctorObserveService is root's observe-only doctor run. Each sandbox
// directive leaves the checks what they read: /proc, the unit files, the
// node configs, env files and data directories are read-only reads, and
// systemctl reaches systemd over its socket. The writer's only write is in
// /run/anvil_doctor, which systemd creates (root:root 0755) before it sets up
// the read-only view, because ReadWritePaths refuses a missing path; it is
// kept between runs.
func renderDoctorObserveService() string {
	return doctorObserveMarker +
		"[Unit]\n" +
		"Description=Anvil doctor root observation\n\n" +
		"[Service]\n" +
		"Type=oneshot\n" +
		"ExecStart=" + doctorObserveCommand + "\n" +
		"ProtectSystem=strict\n" +
		"ReadWritePaths=/run/anvil_doctor\n" +
		"RuntimeDirectory=anvil_doctor\n" +
		"RuntimeDirectoryMode=0755\n" +
		"RuntimeDirectoryPreserve=yes\n" +
		"NoNewPrivileges=yes\n" +
		"PrivateTmp=yes\n" +
		"TimeoutStartSec=5min\n"
}

func renderDoctorObserveTimer() string {
	return doctorObserveMarker +
		"[Unit]\n" +
		"Description=Anvil doctor root observation timer\n\n" +
		"[Timer]\n" +
		"OnActiveSec=1min\n" +
		"OnBootSec=2min\n" +
		"OnUnitActiveSec=15min\n" +
		"RandomizedDelaySec=60\n\n" +
		"[Install]\n" +
		"WantedBy=timers.target\n"
}

var errDoctorObserveQuery = errors.New("systemd could not report the doctor observation units")

// installDoctorObserveUnits installs or confirms both units the way
// installAutomaticUpdateUnits does: inspect, refuse a unit this release did
// not write, write only what differs, daemon-reload, check that systemd runs
// what was written (otherwise put the earlier files back), then enable the
// timer. A box that already has them, enabled, sees no write and no systemctl
// change. Linux only.
func installDoctorObserveUnits(deps autoUpdateDeps) error {
	if !rootObservationSupported {
		return nil
	}
	names := []string{doctorObserveServiceName, doctorObserveTimerName}
	rendered := []string{renderDoctorObserveService(), renderDoctorObserveTimer()}
	before := make([]inspectedUnit, len(names))
	paths := make([]string, len(names))
	for index, name := range names {
		unit, err := inspectEffectiveUnit(deps, name)
		if err != nil {
			return errDoctorObserveQuery
		}
		if message := doctorObserveRefusal(name, unit, rendered[index]); message != "" {
			return errors.New(message)
		}
		before[index], paths[index] = unit, filepath.Join(deps.paths.systemdDir, name)
	}
	changed := false
	for index := range names {
		if string(before[index].fileRaw()) == rendered[index] {
			continue
		}
		if err := writeAutoUnit(paths[index], rendered[index], deps.owner); err != nil {
			if changed {
				restoreAutomaticUnits(deps, paths, before)
			}
			return err
		}
		changed = true
	}
	if changed {
		if _, err := deps.systemctl("daemon-reload"); err != nil {
			return fmt.Errorf("systemctl daemon-reload: %w", err)
		}
	}
	var timer inspectedUnit
	for index, name := range names {
		unit, err := inspectEffectiveUnit(deps, name)
		if err == nil {
			if message := doctorObserveRefusal(name, unit, rendered[index]); message != "" {
				err = errors.New(message)
			} else if unit.state != effectiveUnitTrusted {
				err = fmt.Errorf("%s did not load as written", name)
			}
		}
		if err != nil {
			if changed {
				restoreAutomaticUnits(deps, paths, before)
			}
			return err
		}
		timer = unit
	}
	if changed || timer.info.UnitFileState != "enabled" {
		if _, err := deps.systemctl("enable", "--now", doctorObserveTimerName); err != nil {
			return fmt.Errorf("enable doctor observation timer: %w", err)
		}
	}
	return nil
}

// doctorObserveRefusal refuses a unit that is not the trusted file in the
// managed directory, that systemd has not loaded as it is on disk, that
// holds content without anvil's marker other than this release's, or that
// systemd runs with an identity or command other than the rendered one. A
// marked unit with other text (another release's) is replaceable: what
// systemd runs from it is checked after this release's text is written.
func doctorObserveRefusal(name string, unit inspectedUnit, rendered string) string {
	if message := automaticUnitTrustMessage(name, unit); message != "" {
		return message
	}
	if raw := unit.fileRaw(); raw != nil && string(raw) != rendered {
		if strings.HasPrefix(string(raw), doctorObserveMarker) {
			return ""
		}
		return automaticUnitForeignMessage(name)
	}
	if unit.state != effectiveUnitTrusted {
		return ""
	}
	if property := doctorObserveValuesDiffer(name, unit.info); property != "" {
		return fmt.Sprintf("%s: systemd runs it with a different %s than the unit file", name, property)
	}
	return ""
}

func doctorObserveValuesDiffer(name string, info effectiveUnit) string {
	if name == doctorObserveTimerName {
		if info.Unit != doctorObserveServiceName {
			return "Unit"
		}
		return ""
	}
	command, _ := parseExecCommand(doctorObserveCommand)
	switch {
	case strings.TrimSpace(info.User) != "":
		return "User"
	case strings.TrimSpace(info.Group) != "":
		return "Group"
	case strings.TrimSpace(info.DynamicUser) != "no":
		return "DynamicUser"
	case !execEntriesMatch(info.ExecStart, info.ExecStartEx, []execCommand{command}):
		return "ExecStart"
	case len(info.ExecStartPre) != 0:
		return "ExecStartPre"
	case len(info.ExecStartPost) != 0:
		return "ExecStartPost"
	case len(info.EnvironmentFiles) != 0:
		return "EnvironmentFiles"
	}
	return ""
}

// reportDoctorObserveUnits is the deploy path's note when the observation
// units could not be installed; the deploy itself goes on.
func reportDoctorObserveUnits(err error) {
	if err != nil {
		fmt.Fprintf(os.Stderr, "doctor observation units: %v\n", err)
	}
}
