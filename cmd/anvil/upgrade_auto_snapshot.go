package main

import (
	"slices"

	"github.com/BSVanon/Anvil/internal/updatepolicy"
)

// effectiveUnitDifference compares every value in one complete systemctl show
// result and returns only the first property name, never either value.
func effectiveUnitDifference(a, b effectiveUnit) string {
	singles := []struct {
		name, a, b string
	}{
		{"LoadState", a.LoadState, b.LoadState}, {"FragmentPath", a.FragmentPath, b.FragmentPath},
		{"DropInPaths", a.DropInPaths, b.DropInPaths}, {"NeedDaemonReload", a.NeedDaemonReload, b.NeedDaemonReload},
		{"UnitFileState", a.UnitFileState, b.UnitFileState}, {"User", a.User, b.User}, {"Group", a.Group, b.Group},
		{"DynamicUser", a.DynamicUser, b.DynamicUser}, {"SupplementaryGroups", a.SupplementaryGroups, b.SupplementaryGroups},
		{"WorkingDirectory", a.WorkingDirectory, b.WorkingDirectory}, {"ProtectSystem", a.ProtectSystem, b.ProtectSystem},
		{"ProtectHome", a.ProtectHome, b.ProtectHome}, {"NoNewPrivileges", a.NoNewPrivileges, b.NoNewPrivileges},
		{"PrivateTmp", a.PrivateTmp, b.PrivateTmp}, {"AmbientCapabilities", a.AmbientCapabilities, b.AmbientCapabilities},
		{"CapabilityBoundingSet", a.CapabilityBoundingSet, b.CapabilityBoundingSet}, {"ReadWritePaths", a.ReadWritePaths, b.ReadWritePaths},
		{"StateDirectory", a.StateDirectory, b.StateDirectory}, {"ExtensionDirectories", a.ExtensionDirectories, b.ExtensionDirectories},
		{"Unit", a.Unit, b.Unit},
	}
	for _, value := range singles {
		if value.a != value.b {
			return value.name
		}
	}
	lists := []struct {
		name string
		a, b []string
	}{
		{"ExecStart", a.ExecStart, b.ExecStart}, {"ExecStartEx", a.ExecStartEx, b.ExecStartEx},
		{"ExecStartPre", a.ExecStartPre, b.ExecStartPre}, {"ExecStartPost", a.ExecStartPost, b.ExecStartPost},
		{"EnvironmentFiles", a.EnvironmentFiles, b.EnvironmentFiles},
		{"TimersCalendar", a.TimersCalendar, b.TimersCalendar}, {"TimersMonotonic", a.TimersMonotonic, b.TimersMonotonic},
	}
	for _, value := range lists {
		if !slices.Equal(value.a, value.b) {
			return value.name
		}
	}
	for _, property := range effectiveNodeMountProperties {
		if a.Mounts[property] != b.Mounts[property] {
			return property
		}
	}
	return ""
}

func dropInSnapshotsEqual(a, b []updatepolicy.UnitDropInDir) bool {
	if len(a) != len(b) {
		return false
	}
	for index := range a {
		if a[index].Path != b[index].Path || !slices.Equal(a[index].Entries, b[index].Entries) {
			return false
		}
	}
	return true
}
