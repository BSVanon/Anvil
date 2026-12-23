package main

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/BSVanon/Anvil/internal/updatepolicy"
)

// Root recognizes a node unit by the values systemd runs it with. A drop-in,
// whoever wrote it, is accepted when every relied-on value still equals what
// the trusted unit file says; otherwise the unit is refused with a fixed
// reason naming the first value that differs.
const (
	nodeReasonUnitFile       = updatepolicy.UnitReasonUnitFile
	nodeReasonUnitFileValues = updatepolicy.UnitReasonUnitFileValues
	nodeReasonFiles          = updatepolicy.UnitReasonDropInPaths
	nodeReasonRecheck        = updatepolicy.UnitReasonUnitCheckChanged
	nodeReasonQuery          = updatepolicy.UnitReasonUnitQueryFailed
)

var nodeReasonMessages = map[string]string{
	nodeReasonUnitFile:                      "the unit file is not a regular root-owned file that only root can change",
	nodeReasonUnitFileValues:                "the unit file does not name exactly one usable user and data directory, at most one group, and only plain commands",
	nodeReasonFiles:                         "a file systemd reports for the unit cannot be read",
	nodeReasonRecheck:                       "systemd could not confirm that the unit stayed unchanged during the check",
	nodeReasonQuery:                         "systemd could not report the unit (the query failed, timed out, or answered unusably)",
	updatepolicy.UnitReasonLoadState:        "systemd has not loaded the unit",
	updatepolicy.UnitReasonFragmentPath:     "systemd loads the unit from a different file",
	updatepolicy.UnitReasonNeedDaemonReload: "the unit changed on disk since systemd loaded it; run 'sudo systemctl daemon-reload'",
}

// nodeReasonMessage is the fixed doctor text for a reason.
func nodeReasonMessage(reason string) string {
	if message, ok := nodeReasonMessages[reason]; ok {
		return message
	}
	return "systemd runs the unit with a different " + reason + " than the unit file"
}

type nodeJudgment struct {
	Service string
	Target  autoServiceTarget // the node as systemd runs it, when Reason is empty
	Reason  string            // why root does not recognize the unit
	DropIns []string

	file  *autoServiceTarget // the node the trusted file names: where the record goes
	files []updatepolicy.UnitFileFingerprint
	dirs  []updatepolicy.UnitDropInDir
}

// judgeNodeUnits judges every node unit in the managed directory and records
// each judgment in that node's data directory for the node's own API.
func judgeNodeUnits(deps autoUpdateDeps) ([]nodeJudgment, error) {
	return inspectNodeUnits(deps, true)
}

func inspectNodeUnits(deps autoUpdateDeps, record bool) ([]nodeJudgment, error) {
	entries, err := os.ReadDir(deps.paths.systemdDir)
	if err != nil {
		return nil, err
	}
	var judgments []nodeJudgment
	nodeQueryFailed := false
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasPrefix(name, "anvil-") || !strings.HasSuffix(name, ".service") {
			continue
		}
		service := strings.TrimSuffix(name, ".service")
		info, queryErr := deps.unitInfo(name)
		// The on-disk classifier describes what systemd would load after a reload.
		if queryErr == nil && info.NeedDaemonReload == "no" {
			unit, _ := classifyAnvilUnit(deps.paths.systemdDir, service, filepath.Join(deps.paths.systemdDir, name))
			if unit.kind == nonNodeUnit {
				continue
			}
		}
		if queryErr != nil {
			var incomplete *incompleteUnitPropertyError
			if !errors.As(queryErr, &incomplete) {
				var blocks bool
				judgments, blocks = appendQueryFailure(deps, judgments, service)
				nodeQueryFailed = nodeQueryFailed || blocks
				continue
			}
			judgment := judgeNodeUnit(deps, service, info)
			judgment.Reason = incomplete.property
			if record {
				recordNodeJudgment(deps, judgment)
			}
			judgments = append(judgments, judgment)
			continue
		}
		judgment := judgeNodeUnit(deps, service, info)
		if record {
			recordNodeJudgment(deps, judgment)
		}
		judgments = append(judgments, judgment)
	}
	sort.Slice(judgments, func(i, j int) bool { return judgments[i].Service < judgments[j].Service })
	if nodeQueryFailed {
		return judgments, errNodeUnitQuery
	}
	return judgments, nil
}

// scanRootAutoServiceTargets returns the recognized nodes and marks every
// other node unit unit_unrecognized.
func scanRootAutoServiceTargets(deps autoUpdateDeps) ([]autoServiceTarget, map[string]string, error) {
	reasons := make(map[string]string)
	judgments, err := judgeNodeUnits(deps)
	if err != nil {
		return nil, reasons, err
	}
	var targets []autoServiceTarget
	for _, judgment := range judgments {
		if judgment.Reason != "" {
			reasons[judgment.Service] = updatepolicy.ReasonUnitUnrecognized
			continue
		}
		targets = append(targets, judgment.Target)
	}
	return targets, reasons, nil
}

func judgeNodeUnit(deps autoUpdateDeps, service string, info effectiveUnit) nodeJudgment {
	name := service + ".service"
	expected := filepath.Join(deps.paths.systemdDir, name)
	judgment := nodeJudgment{Service: service, DropIns: strings.Fields(info.DropInPaths)}
	raw, trusted := readTrustedUnit(expected, deps.scope.UID)
	if !trusted {
		judgment.Reason = nodeReasonUnitFile
		return judgment
	}
	file, ok := parseNodeUnitFile(service, raw, deps.lookupUser)
	if !ok {
		judgment.Reason = nodeReasonUnitFileValues
		return judgment
	}
	judgment.file = &file.target
	var filesOK bool
	judgment.files, judgment.dirs, filesOK = fingerprintNodeUnit(deps.paths.systemdDir, name, expected, judgment.DropIns, file.target.UID, file.target.GID)
	judgment.Reason = nodeValuesDiffer(expected, file, info)
	if judgment.Reason == "" && !filesOK {
		judgment.Reason = nodeReasonFiles
	}
	if judgment.Reason == "" && !dropInPathsMatchSnapshot(judgment.DropIns, judgment.dirs) {
		judgment.Reason = nodeReasonFiles
	}
	if judgment.Reason == "" {
		after, err := deps.unitInfo(name)
		if err != nil {
			var incomplete *incompleteUnitPropertyError
			if errors.As(err, &incomplete) {
				judgment.Reason = incomplete.property
			} else {
				judgment.Reason = nodeReasonRecheck
			}
		} else if property := effectiveUnitDifference(info, after); property != "" {
			judgment.Reason = property
		} else {
			afterDropIns := strings.Fields(after.DropInPaths)
			files, dirs, filesOK := fingerprintNodeUnit(deps.paths.systemdDir, name, expected, afterDropIns, file.target.UID, file.target.GID)
			switch {
			case !filesOK || !dropInPathsMatchSnapshot(afterDropIns, dirs):
				judgment.Reason = nodeReasonFiles
			case !slices.Equal(judgment.files, files) || !dropInSnapshotsEqual(judgment.dirs, dirs):
				judgment.Reason = nodeReasonRecheck
			}
		}
	}
	if judgment.Reason == "" {
		judgment.Target = file.target
	}
	return judgment
}

func dropInPathsMatchSnapshot(reported []string, dirs []updatepolicy.UnitDropInDir) bool {
	actual := append([]string(nil), reported...)
	sort.Strings(actual)
	var snapshot []string
	for _, dir := range dirs {
		for _, entry := range dir.Entries {
			snapshot = append(snapshot, filepath.Join(dir.Path, entry))
		}
	}
	sort.Strings(snapshot)
	return slices.Equal(actual, snapshot)
}

// nodeUnitFile is what the trusted unit file says: the node, its group, and
// its commands.
type nodeUnitFile struct {
	target   autoServiceTarget
	commands []execCommand
	pre      []execCommand
}

func parseNodeUnitFile(service string, raw []byte, lookup func(string) (int, int, error)) (nodeUnitFile, bool) {
	users, dataDirs, groups := unitValues(raw, "User="), unitValues(raw, "ReadWritePaths="), unitValues(raw, "Group=")
	if len(users) != 1 || users[0] != "anvil" || len(dataDirs) != 1 || len(groups) != 1 || groups[0] != "anvil" {
		return nodeUnitFile{}, false
	}
	target, ok := autoServiceTargetFromValues(service, users[0], dataDirs[0], lookup)
	if !ok {
		return nodeUnitFile{}, false
	}
	file := nodeUnitFile{target: target}
	for _, value := range unitValues(raw, "ExecStart=") {
		command, ok := parseExecCommand(value)
		if !ok {
			return nodeUnitFile{}, false
		}
		file.commands = append(file.commands, command)
	}
	configPath, ok := nodeConfigPath(file.commands)
	if !ok || len(file.commands) != 1 || file.commands[0].argv != file.commands[0].path+" -config "+configPath {
		return nodeUnitFile{}, false
	}
	file.target.ConfigPath = configPath
	for _, value := range unitValues(raw, "ExecStartPre=") {
		command, ok := parseExecCommand(value)
		if !ok {
			return nodeUnitFile{}, false
		}
		file.pre = append(file.pre, command)
	}
	return file, true
}

func nodeValuesDiffer(expected string, file nodeUnitFile, info effectiveUnit) string {
	switch {
	case info.LoadState != "loaded":
		return updatepolicy.UnitReasonLoadState
	case info.FragmentPath != expected:
		return updatepolicy.UnitReasonFragmentPath
	case info.NeedDaemonReload != "no":
		return updatepolicy.UnitReasonNeedDaemonReload
	case strings.TrimSpace(info.User) != "anvil":
		return updatepolicy.UnitReasonUser
	case strings.TrimSpace(info.Group) != "anvil":
		return updatepolicy.UnitReasonGroup
	case strings.TrimSpace(info.DynamicUser) != "no":
		return updatepolicy.UnitReasonDynamicUser
	case strings.TrimSpace(info.SupplementaryGroups) != "":
		return updatepolicy.UnitReasonSupplementaryGroups
	case !execEntriesMatch(info.ExecStart, info.ExecStartEx, file.commands):
		return updatepolicy.UnitReasonExecStart
	case len(file.pre) != 1 || file.pre[0].path != file.commands[0].path || file.pre[0].argv != file.pre[0].path+" doctor --locks-only" || !execCommandEntriesMatch(info.ExecStartPre, file.pre):
		return updatepolicy.UnitReasonExecStartPre
	case len(info.ExecStartPost) != 0:
		return updatepolicy.UnitReasonExecStartPost
	case strings.TrimSpace(info.WorkingDirectory) != filepath.Dir(file.commands[0].path):
		return updatepolicy.UnitReasonWorkingDirectory
	case strings.TrimSpace(info.ProtectSystem) != "strict":
		return updatepolicy.UnitReasonProtectSystem
	case strings.TrimSpace(info.ProtectHome) != "yes":
		return updatepolicy.UnitReasonProtectHome
	case strings.TrimSpace(info.NoNewPrivileges) != "yes":
		return updatepolicy.UnitReasonNoNewPrivileges
	case strings.TrimSpace(info.PrivateTmp) != "yes":
		return updatepolicy.UnitReasonPrivateTmp
	case !nodeCapabilitiesMatch(info):
		return nodeCapabilitiesReason(info)
	case !environmentFilesMatch(info.EnvironmentFiles, file.target.ConfigPath):
		return updatepolicy.UnitReasonEnvironmentFiles
	case strings.TrimSpace(info.StateDirectory) != "":
		return updatepolicy.UnitReasonStateDirectory
	case strings.TrimSpace(info.ExtensionDirectories) != "":
		return updatepolicy.UnitReasonExtensionDirectories
	case !sameDataDir(info.ReadWritePaths, file.target.DataDir):
		return updatepolicy.UnitReasonReadWritePaths
	}
	for _, property := range effectiveNodeMountProperties {
		if strings.TrimSpace(info.Mounts[property]) != "" {
			return property
		}
	}
	return ""
}

func execCommandEntriesMatch(entries []string, commands []execCommand) bool {
	if len(entries) != len(commands) {
		return false
	}
	for index, command := range commands {
		if !execEntryIs(entries[index], command, "ignore_errors=no") {
			return false
		}
	}
	return true
}

func environmentFilesMatch(entries []string, configPath string) bool {
	want := strings.TrimSuffix(configPath, filepath.Ext(configPath)) + ".env (ignore_errors=no)"
	return len(entries) == 1 && entries[0] == want
}

func nodeCapabilitiesMatch(info effectiveUnit) bool {
	ambient := strings.TrimSpace(info.AmbientCapabilities)
	bounding := strings.TrimSpace(info.CapabilityBoundingSet)
	return ambient == "" && bounding == "" || ambient == "cap_net_bind_service" && bounding == "cap_net_bind_service"
}

func nodeCapabilitiesReason(info effectiveUnit) string {
	if strings.TrimSpace(info.AmbientCapabilities) != "" && strings.TrimSpace(info.AmbientCapabilities) != "cap_net_bind_service" {
		return updatepolicy.UnitReasonAmbientCapabilities
	}
	return updatepolicy.UnitReasonCapabilityBoundingSet
}

func sameDataDir(value, dataDir string) bool {
	fields := strings.Fields(value)
	if len(fields) != 1 {
		return false
	}
	path := fields[0]
	if unquoted, err := strconv.Unquote(path); err == nil {
		path = unquoted
	}
	return path == dataDir
}

// execCommand is a plain unit-file command: an absolute program and
// arguments with no prefix, quoting, escape, variable or specifier, so the
// command systemd reports can be compared exactly.
type execCommand struct {
	path string
	argv string
}

func parseExecCommand(value string) (execCommand, bool) {
	if strings.ContainsAny(value, "\"'%$\\;") {
		return execCommand{}, false
	}
	fields := strings.Fields(value)
	if len(fields) == 0 || !filepath.IsAbs(fields[0]) {
		return execCommand{}, false
	}
	return execCommand{path: fields[0], argv: strings.Join(fields, " ")}, true
}

func nodeConfigPath(commands []execCommand) (string, bool) {
	configPath := ""
	for _, command := range commands {
		fields := strings.Fields(command.argv)
		for index := 1; index < len(fields); index++ {
			if fields[index] != "-config" && fields[index] != "--config" {
				continue
			}
			if configPath != "" || index+1 >= len(fields) {
				return "", false
			}
			configPath = fields[index+1]
			if !filepath.IsAbs(configPath) || filepath.Clean(configPath) != configPath {
				return "", false
			}
			index++
		}
	}
	return configPath, configPath != ""
}

// execEntriesMatch compares systemd's ExecStart and ExecStartEx entries with
// the file's commands: the same
// program and arguments, errors not ignored, and no prefix flags.
func execEntriesMatch(entries, exEntries []string, commands []execCommand) bool {
	if len(entries) != len(commands) || len(exEntries) != len(commands) {
		return false
	}
	for index, command := range commands {
		if !execEntryIs(entries[index], command, "ignore_errors=no") {
			return false
		}
		if !execEntryIs(exEntries[index], command, "flags=") {
			return false
		}
	}
	return true
}

// execEntryIs matches one entry systemctl prints, such as
// `{ path=/p ; argv[]=/p a ; ignore_errors=no ; start_time=[n/a] ; ... }`.
// Each field must appear exactly once, so an argument that imitates the
// field separator cannot pass.
func execEntryIs(entry string, command execCommand, field string) bool {
	key, _, _ := strings.Cut(field, "=")
	return strings.HasPrefix(entry, "{ path="+command.path+" ; argv[]="+command.argv+" ; "+field+" ; ") &&
		strings.Count(entry, " ; argv[]=") == 1 && strings.Count(entry, " ; "+key+"=") == 1
}
