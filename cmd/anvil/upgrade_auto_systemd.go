package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"
)

// Root asks systemd for the unit it actually runs before trusting, migrating
// or reporting a unit. The request is fixed, time-limited and size-limited.
const (
	effectiveUnitQueryTimeout = 5 * time.Second
	maxEffectiveUnitOutput    = 64 << 10
)

// The relied-on properties, named here and nowhere else. Root asks for one
// list per unit kind and judges a unit only by these values; each kind is
// asked only for the properties it has.
//   - Every unit: how systemd loaded it and from which files.
//   - A node service: who runs it, the command (which names the config
//     file), the data directory it may write, and every property that would
//     show it a different file tree than root sees.
//   - The scheduler service: who runs it and the command.
//   - The scheduler timer: the unit it starts and when.
var (
	effectiveUnitProperties            = []string{"LoadState", "FragmentPath", "DropInPaths", "NeedDaemonReload", "UnitFileState"}
	effectiveNodeMountProperties       = []string{"BindPaths", "BindReadOnlyPaths", "RootDirectory", "RootImage", "TemporaryFileSystem", "MountImages"}
	effectiveServiceBaselineProperties = []string{
		"User", "Group", "DynamicUser", "SupplementaryGroups", "WorkingDirectory",
		"ProtectSystem", "ProtectHome", "NoNewPrivileges", "PrivateTmp",
		"AmbientCapabilities", "CapabilityBoundingSet", "ExecStart", "ExecStartEx",
		"ExecStartPre", "ExecStartPost", "EnvironmentFiles", "StateDirectory", "ExtensionDirectories", "ReadWritePaths",
	}
	effectiveServiceProperties = append(append(append([]string{}, effectiveUnitProperties...),
		effectiveServiceBaselineProperties...), effectiveNodeMountProperties...)
	effectiveSchedulerProperties = append(append([]string{}, effectiveUnitProperties...), append(effectiveServiceBaselineProperties, effectiveNodeMountProperties...)...)
	effectiveTimerProperties     = append(append([]string{}, effectiveUnitProperties...), "Unit", "TimersCalendar", "TimersMonotonic")

	// Repeatable properties print one line per entry. systemd omits an empty
	// property, though older versions also printed one empty line.
	repeatableUnitProperties = []string{"ExecStart", "ExecStartEx", "ExecStartPre", "ExecStartPost", "EnvironmentFiles", "TimersCalendar", "TimersMonotonic"}
)

func effectivePropertiesFor(unit string) []string {
	switch {
	case strings.HasSuffix(unit, ".timer"):
		return effectiveTimerProperties
	case unit == autoServiceName:
		return effectiveSchedulerProperties
	}
	return effectiveServiceProperties
}

type systemdShowRunner func(context.Context, ...string) ([]byte, error)

type effectiveUnit struct {
	LoadState             string
	FragmentPath          string
	DropInPaths           string
	NeedDaemonReload      string
	UnitFileState         string
	User                  string
	Group                 string
	DynamicUser           string
	SupplementaryGroups   string
	WorkingDirectory      string
	ProtectSystem         string
	ProtectHome           string
	NoNewPrivileges       string
	PrivateTmp            string
	AmbientCapabilities   string
	CapabilityBoundingSet string
	ReadWritePaths        string
	StateDirectory        string
	ExtensionDirectories  string
	Unit                  string
	ExecStart             []string
	ExecStartEx           []string
	ExecStartPre          []string
	ExecStartPost         []string
	EnvironmentFiles      []string
	TimersCalendar        []string
	TimersMonotonic       []string
	Mounts                map[string]string
}

var (
	errUnitQueryFailed     = errors.New("systemd unit query failed")
	errUnitQueryTooLarge   = errors.New("systemd unit query output is too large")
	errUnitQueryInvalid    = errors.New("systemd unit query output is invalid")
	errUnitQueryIncomplete = errors.New("systemd unit query output is incomplete")
)

type incompleteUnitPropertyError struct {
	property string
}

func (err *incompleteUnitPropertyError) Error() string {
	return fmt.Sprintf("%s: %s", errUnitQueryIncomplete, err.property)
}

func (err *incompleteUnitPropertyError) Unwrap() error { return errUnitQueryIncomplete }

func effectiveUnitQueryArgs(unit string) []string {
	args := []string{"show", unit, "--no-pager", "--all"}
	for _, property := range effectivePropertiesFor(unit) {
		args = append(args, "--property="+property)
	}
	return args
}

func queryEffectiveUnit(unit string, runner systemdShowRunner) (effectiveUnit, error) {
	ctx, cancel := context.WithTimeout(context.Background(), effectiveUnitQueryTimeout)
	defer cancel()
	raw, err := runner(ctx, effectiveUnitQueryArgs(unit)...)
	if err != nil {
		return effectiveUnit{}, errUnitQueryFailed
	}
	if len(raw) > maxEffectiveUnitOutput {
		return effectiveUnit{}, errUnitQueryTooLarge
	}
	return parseEffectiveUnit(raw, effectivePropertiesFor(unit))
}

// parseEffectiveUnit accepts only the asked-for properties: a single-valued
// one exactly once, a repeatable one any number of times (including none).
func parseEffectiveUnit(raw []byte, properties []string) (effectiveUnit, error) {
	values := make(map[string]string, len(properties))
	lists := make(map[string][]string)
	seen := make(map[string]bool, len(properties))
	for _, line := range strings.Split(string(raw), "\n") {
		if line == "" {
			continue
		}
		key, value, found := strings.Cut(line, "=")
		if !found || !containsProperty(properties, key) {
			return effectiveUnit{}, errUnitQueryInvalid
		}
		if containsProperty(repeatableUnitProperties, key) {
			seen[key] = true
			if value != "" {
				lists[key] = append(lists[key], value)
			}
			continue
		}
		if seen[key] {
			return effectiveUnit{}, errUnitQueryInvalid
		}
		seen[key] = true
		values[key] = value
	}
	unit := effectiveUnit{
		LoadState: values["LoadState"], FragmentPath: values["FragmentPath"], DropInPaths: values["DropInPaths"],
		NeedDaemonReload: values["NeedDaemonReload"], UnitFileState: values["UnitFileState"],
		User: values["User"], Group: values["Group"], DynamicUser: values["DynamicUser"],
		SupplementaryGroups: values["SupplementaryGroups"], WorkingDirectory: values["WorkingDirectory"],
		ProtectSystem: values["ProtectSystem"], ProtectHome: values["ProtectHome"], NoNewPrivileges: values["NoNewPrivileges"],
		PrivateTmp: values["PrivateTmp"], AmbientCapabilities: values["AmbientCapabilities"], CapabilityBoundingSet: values["CapabilityBoundingSet"],
		ReadWritePaths: values["ReadWritePaths"], StateDirectory: values["StateDirectory"], ExtensionDirectories: values["ExtensionDirectories"], Unit: values["Unit"],
		ExecStart: lists["ExecStart"], ExecStartEx: lists["ExecStartEx"],
		ExecStartPre: lists["ExecStartPre"], ExecStartPost: lists["ExecStartPost"], EnvironmentFiles: lists["EnvironmentFiles"],
		TimersCalendar: lists["TimersCalendar"], TimersMonotonic: lists["TimersMonotonic"],
		Mounts: make(map[string]string),
	}
	for _, property := range effectiveNodeMountProperties {
		if value, ok := values[property]; ok {
			unit.Mounts[property] = value
		}
	}
	for _, property := range properties {
		if !containsProperty(repeatableUnitProperties, property) && !seen[property] {
			return unit, &incompleteUnitPropertyError{property: property}
		}
	}
	return unit, nil
}

func containsProperty(properties []string, key string) bool {
	for _, property := range properties {
		if key == property {
			return true
		}
	}
	return false
}

// runSystemdShow parses only standard output. Diagnostics on standard error
// are bounded and discarded, so a warning line can never be read as a value.
func runSystemdShow(ctx context.Context, args ...string) ([]byte, error) {
	stdout := &boundedCommandOutput{limit: maxEffectiveUnitOutput}
	stderr := &boundedCommandOutput{limit: 4 << 10}
	command := exec.CommandContext(ctx, "systemctl", args...)
	command.Stdout = stdout
	command.Stderr = stderr
	// A process left holding the output pipes cannot keep Run waiting
	// past the deadline.
	command.WaitDelay = time.Second
	err := command.Run()
	if stdout.overflow {
		return nil, errUnitQueryTooLarge
	}
	if err != nil {
		return nil, err
	}
	return stdout.Bytes(), nil
}

type boundedCommandOutput struct {
	bytes.Buffer
	limit    int
	overflow bool
}

func (output *boundedCommandOutput) Write(p []byte) (int, error) {
	remaining := output.limit - output.Len()
	if remaining <= 0 {
		output.overflow = true
		return 0, errors.New("output limit reached")
	}
	if len(p) > remaining {
		_, _ = output.Buffer.Write(p[:remaining])
		output.overflow = true
		return remaining, errors.New("output limit reached")
	}
	return output.Buffer.Write(p)
}
