package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// fakeSystemd answers root's fixed `systemctl show` request from the test
// unit directories, the way systemd would after a daemon-reload, so tests
// drive the real query parser. It merges the managed unit file with every
// drop-in in the directories systemd searches, in file-name order, and
// prints each property in systemd's format. Per-unit fields stand in for
// state systemd holds that the directories do not show.
type fakeSystemd struct {
	dir           string
	unitFileState map[string]string
	extraDropIns  map[string]string
	needReload    map[string]bool
	running       map[string]map[string]string // property overrides; a repeatable one is newline-separated
	failing       map[string]bool
}

func newFakeSystemd(dir string) *fakeSystemd {
	return &fakeSystemd{
		dir: dir, unitFileState: map[string]string{}, extraDropIns: map[string]string{},
		needReload: map[string]bool{}, running: map[string]map[string]string{}, failing: map[string]bool{},
	}
}

func (fake *fakeSystemd) unitInfo(unit string) (effectiveUnit, error) {
	return queryEffectiveUnit(unit, fake.show)
}

// fakeUnitValues is the merged unit: single values where the last setting
// wins, and lists that an empty setting resets.
type fakeUnitValues struct {
	single map[string]string
	lists  map[string][]string
}

var fakeListKeys = map[string]bool{
	"ExecStart": true, "ReadWritePaths": true, "BindPaths": true, "BindReadOnlyPaths": true,
	"ExecStartPre": true, "ExecStartPost": true, "EnvironmentFile": true,
	"StateDirectory": true, "ExtensionDirectories": true,
	"TemporaryFileSystem": true, "MountImages": true, "OnCalendar": true,
	"OnBootSec": true, "OnStartupSec": true, "OnActiveSec": true, "OnUnitActiveSec": true, "OnUnitInactiveSec": true,
}

const fakeDefaultCapabilityBoundingSet = "cap_chown cap_dac_override cap_dac_read_search cap_fowner cap_fsetid cap_kill cap_setgid cap_setuid cap_setpcap cap_linux_immutable cap_net_bind_service cap_net_broadcast cap_net_admin cap_net_raw cap_ipc_lock cap_ipc_owner cap_sys_module cap_sys_rawio cap_sys_chroot cap_sys_ptrace cap_sys_pacct cap_sys_admin cap_sys_boot cap_sys_nice cap_sys_resource cap_sys_time cap_sys_tty_config cap_mknod cap_lease cap_audit_write cap_audit_control cap_setfcap cap_mac_override cap_mac_admin cap_syslog cap_wake_alarm cap_block_suspend cap_audit_read cap_perfmon cap_bpf cap_checkpoint_restore"

func (values *fakeUnitValues) apply(raw []byte) {
	for _, line := range strings.Split(string(raw), "\n") {
		key, value, found := strings.Cut(strings.TrimSpace(line), "=")
		if !found || strings.HasPrefix(key, "#") || strings.HasPrefix(key, "[") {
			continue
		}
		key, value = strings.TrimSpace(key), strings.TrimSpace(value)
		switch {
		case fakeListKeys[key] && value == "":
			delete(values.lists, key)
		case fakeListKeys[key]:
			values.lists[key] = append(values.lists[key], value)
		default:
			values.single[key] = value
		}
	}
}

func (fake *fakeSystemd) dropIns(unit string) []string {
	var found []string
	for _, dir := range systemdUnitDirectories(fake.dir) {
		for _, name := range unitDropInDirNames(unit) {
			matches, _ := filepath.Glob(filepath.Join(dir, name, "*.conf"))
			found = append(found, matches...)
		}
	}
	sort.SliceStable(found, func(i, j int) bool { return filepath.Base(found[i]) < filepath.Base(found[j]) })
	return found
}

func (fake *fakeSystemd) show(_ context.Context, args ...string) ([]byte, error) {
	if len(args) < 4 || args[0] != "show" || args[2] != "--no-pager" || args[3] != "--all" {
		return nil, errors.New("unexpected systemctl request")
	}
	unit := args[1]
	if fake.failing[unit] {
		return nil, errors.New("systemctl failed")
	}
	merged := fakeUnitValues{single: map[string]string{}, lists: map[string][]string{}}
	single := map[string]string{
		"LoadState": "not-found", "NeedDaemonReload": "no", "DynamicUser": "no",
		"ProtectSystem": "no", "ProtectHome": "no", "NoNewPrivileges": "no", "PrivateTmp": "no",
	}
	lists := map[string][]string{}
	dropIns := fake.dropIns(unit)
	path := filepath.Join(fake.dir, unit)
	raw, err := os.ReadFile(path)
	loaded := err == nil
	if loaded {
		single["LoadState"], single["FragmentPath"], single["UnitFileState"] = "loaded", path, "enabled"
		if unit == autoServiceName {
			single["UnitFileState"] = "static"
		}
		merged.apply(raw)
		for _, dropIn := range dropIns {
			if content, readErr := os.ReadFile(dropIn); readErr == nil {
				merged.apply(content)
			}
		}
		fake.render(unit, merged, single, lists)
	}
	if state, ok := fake.unitFileState[unit]; ok {
		single["UnitFileState"] = state
	}
	if extra := fake.extraDropIns[unit]; extra != "" {
		dropIns = append(dropIns, extra)
	}
	single["DropInPaths"] = strings.Join(dropIns, " ")
	if fake.needReload[unit] {
		single["NeedDaemonReload"] = "yes"
	}
	for key, value := range fake.running[unit] {
		if containsProperty(repeatableUnitProperties, key) {
			lists[key] = strings.Split(value, "\n")
			continue
		}
		single[key] = value
	}
	requested := make(map[string]bool, len(args)-4)
	for _, arg := range args[4:] {
		property, ok := strings.CutPrefix(arg, "--property=")
		if !ok {
			return nil, errors.New("unexpected systemctl argument")
		}
		requested[property] = true
	}
	var out strings.Builder
	for _, property := range fakeShowProperties(unit) {
		if !requested[property] {
			continue
		}
		if containsProperty(repeatableUnitProperties, property) {
			for _, entry := range lists[property] {
				out.WriteString(property + "=" + entry + "\n")
			}
			continue
		}
		out.WriteString(property + "=" + single[property] + "\n")
	}
	return []byte(out.String()), nil
}

// fakeShowProperties is the property order systemd 257 prints, rather than
// the order of --property flags. Empty repeatable values are omitted above.
func fakeShowProperties(unit string) []string {
	base := []string{"LoadState", "FragmentPath", "DropInPaths", "UnitFileState", "NeedDaemonReload"}
	if strings.HasSuffix(unit, ".timer") {
		return append([]string{"Unit", "TimersCalendar", "TimersMonotonic"}, base...)
	}
	return append([]string{
		"ExecStartPre", "ExecStart", "ExecStartEx", "ExecStartPost", "EnvironmentFiles",
		"WorkingDirectory", "RootDirectory", "RootImage", "ExtensionDirectories", "MountImages",
		"CapabilityBoundingSet", "AmbientCapabilities", "User", "Group", "DynamicUser", "SupplementaryGroups",
		"ReadWritePaths", "PrivateTmp", "ProtectHome", "ProtectSystem", "NoNewPrivileges", "StateDirectory",
		"BindPaths", "BindReadOnlyPaths", "TemporaryFileSystem",
	}, base...)
}

// render prints the merged values as systemd does for the unit's type.
func (fake *fakeSystemd) render(unit string, merged fakeUnitValues, single map[string]string, lists map[string][]string) {
	if strings.HasSuffix(unit, ".timer") {
		single["Unit"] = strings.TrimSuffix(unit, ".timer") + ".service"
		if value, ok := merged.single["Unit"]; ok {
			single["Unit"] = value
		}
		for _, calendar := range merged.lists["OnCalendar"] {
			switch calendar {
			case "hourly":
				calendar = "*-*-* *:00:00"
			case "daily":
				calendar = "*-*-* 00:00:00"
			}
			lists["TimersCalendar"] = append(lists["TimersCalendar"], "{ OnCalendar="+calendar+" ; next_elapse=(null) }")
		}
		for _, key := range []string{"OnActiveSec", "OnBootSec", "OnStartupSec", "OnUnitActiveSec", "OnUnitInactiveSec"} {
			for _, value := range merged.lists[key] {
				lists["TimersMonotonic"] = append(lists["TimersMonotonic"], "{ "+strings.TrimSuffix(key, "Sec")+"USec="+value+" ; next_elapse=(null) }")
			}
		}
		return
	}
	single["User"], single["Group"] = merged.single["User"], merged.single["Group"]
	if value := merged.single["DynamicUser"]; value != "" {
		single["DynamicUser"] = value
	}
	single["SupplementaryGroups"] = merged.single["SupplementaryGroups"]
	single["WorkingDirectory"] = merged.single["WorkingDirectory"]
	if value := merged.single["ProtectSystem"]; value != "" {
		single["ProtectSystem"] = value
	}
	for _, key := range []string{"ProtectHome", "NoNewPrivileges", "PrivateTmp"} {
		if value := merged.single[key]; value != "" {
			single[key] = strings.NewReplacer("true", "yes", "false", "no").Replace(value)
		}
	}
	single["AmbientCapabilities"] = strings.ToLower(merged.single["AmbientCapabilities"])
	if value, present := merged.single["CapabilityBoundingSet"]; present {
		single["CapabilityBoundingSet"] = strings.ToLower(value)
	} else {
		single["CapabilityBoundingSet"] = fakeDefaultCapabilityBoundingSet
	}
	single["StateDirectory"] = strings.Join(merged.lists["StateDirectory"], " ")
	single["ExtensionDirectories"] = strings.Join(merged.lists["ExtensionDirectories"], " ")
	single["RootDirectory"], single["RootImage"] = merged.single["RootDirectory"], merged.single["RootImage"]
	for _, key := range []string{"ReadWritePaths", "BindPaths", "BindReadOnlyPaths", "TemporaryFileSystem", "MountImages"} {
		single[key] = strings.Join(merged.lists[key], " ")
	}
	for _, key := range []string{"ExecStart", "ExecStartPre", "ExecStartPost"} {
		for _, command := range merged.lists[key] {
			plain, ignore, flags := fakeExecPrefix(command)
			fields := strings.Fields(plain)
			if len(fields) == 0 {
				continue
			}
			head := "{ path=" + fields[0] + " ; argv[]=" + strings.Join(fields, " ") + " ; "
			tail := " ; start_time=[n/a] ; stop_time=[n/a] ; pid=0 ; code=(null) ; status=0/0 }"
			lists[key] = append(lists[key], head+"ignore_errors="+ignore+tail)
			if key == "ExecStart" {
				lists["ExecStartEx"] = append(lists["ExecStartEx"], head+"flags="+flags+tail)
			}
		}
	}
	for _, path := range merged.lists["EnvironmentFile"] {
		lists["EnvironmentFiles"] = append(lists["EnvironmentFiles"], path+" (ignore_errors=no)")
	}
}

// fakeExecPrefix strips systemd's command prefixes and reports them the way
// ExecStart (ignore_errors) and ExecStartEx (flags) print them.
func fakeExecPrefix(command string) (string, string, string) {
	ignore, flags := "no", []string{}
	names := map[byte]string{'-': "ignore-failure", '+': "privileged", '!': "no-setuid", ':': "no-env-expand"}
	for len(command) > 0 {
		name, ok := names[command[0]]
		if !ok {
			break
		}
		if command[0] == '-' {
			ignore = "yes"
		}
		flags = append(flags, name)
		command = command[1:]
	}
	return command, ignore, strings.Join(flags, " ")
}
