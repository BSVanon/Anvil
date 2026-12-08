package main

import (
	"path/filepath"
	"strconv"

	"github.com/BSVanon/Anvil/internal/config"
)

// doctorChildMask is what doctor looks for on a child directory: an "other"
// bit. A group bit on a child is hidden by the owner-only root, and the topic
// CLI run as root makes the topics directory 0750 on purpose.
const doctorChildMask = 0o007

// nodeDataDirs is the data directory of the doctored config plus those of
// its node-*.toml siblings, without repeats.
func nodeDataDirs(configPath, doctoredDataDir string) []string {
	dirs := []string{doctoredDataDir}
	seen := map[string]bool{filepath.Clean(doctoredDataDir): true}
	for _, path := range nodeConfigFiles(configPath) {
		if filepath.Clean(path) == filepath.Clean(configPath) {
			continue
		}
		cfg, err := config.Load(path)
		if err != nil || cfg.Node.DataDir == "" || seen[filepath.Clean(cfg.Node.DataDir)] {
			continue
		}
		seen[filepath.Clean(cfg.Node.DataDir)] = true
		dirs = append(dirs, cfg.Node.DataDir)
	}
	return dirs
}

// doctorDataDirPrivacy reports a data directory, or a child directory owned
// by the node user, that other accounts can read, and with a fix clears the
// group and other bits on those directories only.
func doctorDataDirPrivacy(configPath, doctoredDataDir string, fix, yes bool) int {
	account, err := lookupDoctorDaemonUser("anvil")
	if err != nil {
		skip("data directory privacy: not checked (the anvil account was not found)")
		return 0
	}
	uid, err := strconv.Atoi(account.Uid)
	if err != nil {
		skip("data directory privacy: not checked (the anvil account has no numeric id)")
		return 0
	}
	issues := 0
	for _, dir := range nodeDataDirs(configPath, doctoredDataDir) {
		issues += doctorDataDirOne(dir, uid, fix, yes)
	}
	return issues
}

func doctorDataDirOne(dir string, uid int, fix, yes bool) int {
	report, err := privateDataDirs(dir, uid, false, doctorChildMask)
	if err != nil {
		skip("%s: data directory privacy not checked (%v)", dir, err)
		return 0
	}
	issues := 0
	if report.RootForeign {
		warn("%s is not owned by the anvil user and other accounts can access it; set its owner to the anvil user, then run doctor again", dir)
		issues++
	}
	if len(report.Failed) > 0 {
		fail("%s: %d director(ies) could not be inspected or changed", dir, len(report.Failed))
		issues++
	}
	if len(report.Changed) == 0 {
		if !report.RootForeign && len(report.Failed) == 0 {
			pass("%s and its folders are owner-only", dir)
		}
		return issues
	}
	fail("%s: %d director(ies) owned by the anvil user can be read by other accounts", dir, len(report.Changed))
	if !fix {
		return issues + 1
	}
	if effectiveUID() != 0 {
		warn("%s: fixing this needs root: run sudo anvil doctor --yes", dir)
		return issues + 1
	}
	if !confirm(yes, "    Clear group and other access on those directories (files and owners are not changed)?") {
		return issues + 1
	}
	if _, err := privateDataDirs(dir, uid, true, doctorChildMask); err != nil {
		fail("%s: could not make the directories private: %v", dir, err)
		return issues + 1
	}
	// Look again: a change that did not stick must never read as fixed.
	after, err := privateDataDirs(dir, uid, false, doctorChildMask)
	if err != nil || len(after.Changed) > 0 || len(after.Failed) > 0 {
		fail("%s: some directories can still be read by other accounts after the fix", dir)
		return issues + 1
	}
	pass("%s: directories are now owner-only", dir)
	return issues
}
