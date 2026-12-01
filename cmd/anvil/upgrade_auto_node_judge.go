package main

import (
	"errors"
	"os"
	"path/filepath"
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
	nodeReasonUnitFile       = "unit_file"
	nodeReasonUnitFileValues = "unit_file_values"
	nodeReasonFiles          = "DropInPaths"
)

var nodeReasonMessages = map[string]string{
	nodeReasonUnitFile:       "the unit file is not a regular root-owned file that only root can change",
	nodeReasonUnitFileValues: "the unit file does not name exactly one usable user and data directory, at most one group, and only plain commands",
	nodeReasonFiles:          "a file systemd reports for the unit cannot be read",
	"LoadState":              "systemd has not loaded the unit",
	"FragmentPath":           "systemd loads the unit from a different file",
	"NeedDaemonReload":       "the unit changed on disk since systemd loaded it; run 'sudo systemctl daemon-reload'",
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
	entries, err := os.ReadDir(deps.paths.systemdDir)
	if err != nil {
		return nil, err
	}
	var judgments []nodeJudgment
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasPrefix(name, "anvil-") || !strings.HasSuffix(name, ".service") {
			continue
		}
		info, queryErr := deps.unitInfo(name)
		if queryErr != nil {
			return nil, errors.New("systemd could not report a node unit")
		}
		judgment := judgeNodeUnit(deps, strings.TrimSuffix(name, ".service"), info)
		recordNodeJudgment(deps, judgment)
		judgments = append(judgments, judgment)
	}
	sort.Slice(judgments, func(i, j int) bool { return judgments[i].Service < judgments[j].Service })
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
	file, ok := parseNodeUnitFile(service, raw)
	if !ok {
		judgment.Reason = nodeReasonUnitFileValues
		return judgment
	}
	judgment.file = &file.target
	var filesOK bool
	judgment.files, judgment.dirs, filesOK = fingerprintNodeUnit(deps.paths.systemdDir, name, expected, judgment.DropIns)
	judgment.Reason = nodeValuesDiffer(expected, file, info)
	if judgment.Reason == "" && !filesOK {
		judgment.Reason = nodeReasonFiles
	}
	if judgment.Reason == "" {
		judgment.Target = file.target
	}
	return judgment
}

// nodeUnitFile is what the trusted unit file says: the node, its group, and
// its commands.
type nodeUnitFile struct {
	target   autoServiceTarget
	group    string
	commands []execCommand
}

func parseNodeUnitFile(service string, raw []byte) (nodeUnitFile, bool) {
	users, dataDirs, groups := unitValues(raw, "User="), unitValues(raw, "ReadWritePaths="), unitValues(raw, "Group=")
	if len(users) != 1 || len(dataDirs) != 1 || len(groups) > 1 {
		return nodeUnitFile{}, false
	}
	target, ok := autoServiceTargetFromValues(service, users[0], dataDirs[0])
	if !ok {
		return nodeUnitFile{}, false
	}
	file := nodeUnitFile{target: target}
	if len(groups) == 1 {
		file.group = groups[0]
	}
	for _, value := range unitValues(raw, "ExecStart=") {
		command, ok := parseExecCommand(value)
		if !ok {
			return nodeUnitFile{}, false
		}
		file.commands = append(file.commands, command)
	}
	return file, true
}

func nodeValuesDiffer(expected string, file nodeUnitFile, info effectiveUnit) string {
	switch {
	case info.LoadState != "loaded":
		return "LoadState"
	case info.FragmentPath != expected:
		return "FragmentPath"
	case info.NeedDaemonReload != "no":
		return "NeedDaemonReload"
	case strings.TrimSpace(info.User) != file.target.User:
		return "User"
	case strings.TrimSpace(info.Group) != file.group:
		return "Group"
	case !execEntriesMatch(info.ExecStart, info.ExecStartEx, file.commands):
		return "ExecStart"
	case !sameDataDir(info.ReadWritePaths, file.target.DataDir):
		return "ReadWritePaths"
	}
	for _, property := range effectiveNodeMountProperties {
		if strings.TrimSpace(info.Mounts[property]) != "" {
			return property
		}
	}
	return ""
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

// execEntriesMatch compares systemd's ExecStart entries, and its ExecStartEx
// entries when this systemd prints them, with the file's commands: the same
// program and arguments, errors not ignored, and no prefix flags.
func execEntriesMatch(entries, exEntries []string, commands []execCommand) bool {
	if len(entries) != len(commands) || (len(exEntries) != 0 && len(exEntries) != len(commands)) {
		return false
	}
	for index, command := range commands {
		if !execEntryIs(entries[index], command, "ignore_errors=no") {
			return false
		}
		if len(exEntries) != 0 && !execEntryIs(exEntries[index], command, "flags=") {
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
