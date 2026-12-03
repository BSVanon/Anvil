package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/BSVanon/Anvil/internal/api"
	"github.com/BSVanon/Anvil/internal/updatepolicy"
)

// Root records each node judgment in that node's data directory, and the
// node's own API reports it. Root never reads a record back: every root path
// judges the unit afresh from systemd, so a record the daemon user rewrote
// can mislead nothing but that node's own API answers.

// fingerprintNodeUnit fingerprints every file systemd reported for the unit
// and lists every drop-in directory root considered: each name systemd reads
// drop-ins from in each system unit directory, and the directory of each
// reported drop-in. It reports false when any reported file or directory
// cannot be read.
func fingerprintNodeUnit(systemdDir, name, fragment string, dropIns []string, daemonUID, daemonGID int) ([]updatepolicy.UnitFileFingerprint, []updatepolicy.UnitDropInDir, bool) {
	ok := true
	files := []updatepolicy.UnitFileFingerprint{}
	for _, path := range append([]string{fragment}, dropIns...) {
		fingerprint, err := updatepolicy.StatUnitFileForDaemon(path, daemonUID, daemonGID)
		if err != nil || !filepath.IsAbs(path) || filepath.Clean(path) != path {
			ok = false
			continue
		}
		files = append(files, fingerprint)
	}
	var paths []string
	for _, dir := range systemdUnitDirectories(systemdDir) {
		for _, dirName := range unitDropInDirNames(name) {
			paths = append(paths, filepath.Join(dir, dirName))
		}
	}
	for _, path := range dropIns {
		paths = append(paths, filepath.Dir(path))
	}
	dirs := []updatepolicy.UnitDropInDir{}
	seen := make(map[string]bool, len(paths))
	for _, path := range paths {
		if seen[path] || !filepath.IsAbs(path) {
			continue
		}
		seen[path] = true
		entries, err := listDropInDir(path)
		if err != nil {
			ok = false
			continue
		}
		dirs = append(dirs, updatepolicy.UnitDropInDir{Path: path, Entries: entries})
	}
	if !ok {
		return []updatepolicy.UnitFileFingerprint{}, []updatepolicy.UnitDropInDir{}, false
	}
	return files, dirs, true
}

// listDropInDir returns the sorted `.conf` names systemd would read from a
// drop-in directory; a missing path or a non-directory holds none.
func listDropInDir(path string) ([]string, error) {
	info, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) || (err == nil && !info.IsDir()) {
		return []string{}, nil
	}
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(path)
	if err != nil {
		return nil, err
	}
	names := []string{}
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".conf") {
			names = append(names, entry.Name())
		}
	}
	return names, nil
}

// recordNodeJudgment writes root's judgment where the trusted unit file
// says the node keeps its data. Only root writes it; a failure is reported
// and never changes root's own decision.
func recordNodeJudgment(deps autoUpdateDeps, judgment nodeJudgment) {
	if judgment.file == nil || os.Geteuid() != deps.scope.UID {
		return
	}
	record := updatepolicy.UnitRecord{
		Version: updatepolicy.UnitRecordVersion, Service: judgment.Service, Outcome: updatepolicy.UnitRecognized,
		CheckedAt: deps.now().UTC().Unix(), Files: judgment.files, DropInDirs: judgment.dirs,
	}
	if judgment.Reason != "" {
		record.Outcome, record.Reason = updatepolicy.UnitUnrecognized, judgment.Reason
	}
	if err := deps.scope.WriteUnitRecord(judgment.file.DataDir, judgment.file.UID, record); err != nil {
		fmt.Fprintf(os.Stderr, "automatic update: %s: the unit check could not be recorded for the node's API\n", judgment.Service)
	}
}

// daemonUnitRefusal is why the node's own API refuses a change.
type daemonUnitRefusal struct {
	code   string // unit_unrecognized, unit_changed or unit_unchecked
	reason string // root's fixed reason, for unit_unrecognized
}

// daemonNodeTarget is the daemon's view, which never parses unit files: the
// node is recognized only when root's record says so, every fingerprinted
// file is unchanged, and no drop-in has appeared in a recorded directory or
// in any directory systemd reads the unit's drop-ins from.
func daemonNodeTarget(deps autoUpdateDeps, dataDir string) (autoServiceTarget, *daemonUnitRefusal) {
	if dataDir == "" {
		return autoServiceTarget{}, &daemonUnitRefusal{code: updatepolicy.ReasonUnitUnchecked}
	}
	record, err := deps.scope.ReadUnitRecord(dataDir, os.Geteuid())
	if err != nil {
		return autoServiceTarget{}, &daemonUnitRefusal{code: updatepolicy.ReasonUnitUnchecked}
	}
	if !unitUnchangedSinceRecord(deps.paths.systemdDir, record) {
		return autoServiceTarget{}, &daemonUnitRefusal{code: updatepolicy.ReasonUnitChanged}
	}
	if record.Outcome != updatepolicy.UnitRecognized {
		return autoServiceTarget{}, &daemonUnitRefusal{code: updatepolicy.ReasonUnitUnrecognized, reason: updatepolicy.UnitRecognitionReason(record.Reason)}
	}
	return autoServiceTarget{Service: record.Service, DataDir: dataDir, UID: os.Geteuid(), GID: os.Getegid()}, nil
}

func unitUnchangedSinceRecord(systemdDir string, record updatepolicy.UnitRecord) bool {
	for _, file := range record.Files {
		current, err := updatepolicy.StatUnitFile(file.Path)
		if err != nil || current != file {
			return false
		}
	}
	covered := make(map[string]bool, len(record.DropInDirs))
	for _, dir := range record.DropInDirs {
		entries, err := listDropInDir(dir.Path)
		if err != nil || !slices.Equal(entries, dir.Entries) {
			return false
		}
		covered[dir.Path] = true
	}
	for _, dir := range systemdUnitDirectories(systemdDir) {
		for _, dirName := range unitDropInDirNames(record.Service + ".service") {
			path := filepath.Join(dir, dirName)
			if covered[path] {
				continue
			}
			if entries, err := listDropInDir(path); err != nil || len(entries) != 0 {
				return false
			}
		}
	}
	return true
}

// automaticUpdateTarget is the node a PATCH may change, or the refusal the
// API answers with 409.
func automaticUpdateTarget(deps autoUpdateDeps, dataDir string) (autoServiceTarget, error) {
	target, refusal := daemonNodeTarget(deps, dataDir)
	if refusal == nil {
		return target, nil
	}
	switch refusal.code {
	case updatepolicy.ReasonUnitUnrecognized:
		return autoServiceTarget{}, &api.UpgradeUnitError{Cause: api.ErrUpgradeUnitUnrecognized, Reason: refusal.reason}
	case updatepolicy.ReasonUnitChanged:
		return autoServiceTarget{}, api.ErrUpgradeUnitChanged
	}
	return autoServiceTarget{}, api.ErrUpgradeUnitUnchecked
}
