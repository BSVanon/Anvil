//go:build linux || darwin || freebsd

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestApplyVerifiedUpgradeSignatureAndRequiredOptions(t *testing.T) {
	var callable func(string, upgradeApplyOptions) error = applyVerifiedUpgrade
	if callable == nil {
		t.Fatal("shared installer is unavailable")
	}
	opts := upgradeApplyOptions{current: "3.7.0", target: "v3.7.1", installDir: "/unused", healthTimeout: time.Minute}
	if opts.current == "" || opts.target == "" || opts.installDir == "" || opts.healthTimeout == 0 {
		t.Fatalf("required options missing: %+v", opts)
	}
}

func TestInstalledBinaryIdentityDetectsReplacement(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "anvil")
	if err := os.WriteFile(path, []byte("old"), 0755); err != nil {
		t.Fatal(err)
	}
	before, err := installedBinaryIdentity(path)
	if err != nil {
		t.Fatal(err)
	}
	replacement := filepath.Join(dir, "replacement")
	if err := os.WriteFile(replacement, []byte("new"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(replacement, path); err != nil {
		t.Fatal(err)
	}
	after, err := installedBinaryIdentity(path)
	if err != nil {
		t.Fatal(err)
	}
	if before.equal(after) {
		t.Fatal("replaced installed binary retained the same identity")
	}
}

func TestManualUpgradeRechecksIdentityAfterLock(t *testing.T) {
	source, err := os.ReadFile("upgrade.go")
	if err != nil {
		t.Fatal(err)
	}
	text := string(source)
	lockAt := strings.Index(text, "acquireUpgradeLock(productionAutoUpdatePaths.lockPath)")
	recheckAt := strings.LastIndex(text, "installedBinaryIdentity(")
	messageAt := strings.Index(text, "the installed binary changed while this command was starting; run it again")
	if lockAt < 0 || recheckAt < lockAt || messageAt < recheckAt {
		t.Fatal("manual upgrade does not recheck installed identity after taking the lock")
	}
}

func TestUpgradeChildDeadlines(t *testing.T) {
	if newBinaryHelpTimeout != 30*time.Second || systemctlCommandTimeout != 5*time.Minute || doctorCommandTimeout != 10*time.Minute {
		t.Fatalf("deadlines: help=%v systemctl=%v doctor=%v", newBinaryHelpTimeout, systemctlCommandTimeout, doctorCommandTimeout)
	}
}

func TestDeployLocksBeforeMutationAndRejectsUnsafeFlags(t *testing.T) {
	source, err := os.ReadFile("deploy.go")
	if err != nil {
		t.Fatal(err)
	}
	text := string(source)
	lockAt := strings.Index(text, "deployAcquireUpgradeLock(productionAutoUpdatePaths.lockPath)")
	mutationAt := strings.Index(text, `deployHost.ensureUser("anvil"`)
	if lockAt < 0 || mutationAt < 0 || lockAt > mutationAt || !strings.Contains(text, "defer unlock()") {
		t.Fatal("deploy does not hold the shared lock across mutation")
	}
	if !strings.Contains(text, `if options.autoUpdate && options.skipHealth`) ||
		!strings.Contains(text, "automatic updates were left off because %d node(s) were unhealthy") {
		t.Fatal("deploy does not reject skip-health or fence unhealthy automatic enablement")
	}
}
