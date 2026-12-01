package main

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/BSVanon/Anvil/internal/api"
	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/updatepolicy"
)

func TestAdminUpgradePatchWritesOnlyDesiredFile(t *testing.T) {
	deps, _, _ := automaticTestDeps(t)
	targets, _, err := scanRootAutoServiceTargets(deps)
	if err != nil || len(targets) != 1 {
		t.Fatalf("targets=%v err=%v", targets, err)
	}
	previous := autoUpdateDepsProvider
	autoUpdateDepsProvider = func() autoUpdateDeps { return deps }
	t.Cleanup(func() { autoUpdateDepsProvider = previous })
	runtime := &nodeRuntime{cfg: &config.Config{Node: config.NodeConfig{DataDir: targets[0].DataDir}}}
	admin := runtime.adminConfig()
	enabled, delay := true, int64(172800)
	if _, err := admin.UpgradePatch(&enabled, &delay); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.UpgradePatch(nil, &delay); err != nil {
		t.Fatal(err)
	}
	desired, reason, err := deps.scope.ReadDesired(targets[0].DataDir, targets[0].UID, deps.now())
	if err != nil || reason != updatepolicy.ReasonValid || !desired.Enabled || desired.DelaySeconds != delay || desired.Generation != 2 {
		t.Fatalf("desired=%+v reason=%s err=%v", desired, reason, err)
	}
	// Root's scan above recorded its judgment; the PATCH adds only the
	// desired file.
	entries, err := filepath.Glob(filepath.Join(targets[0].DataDir, "*"))
	if err != nil || len(entries) != 2 || filepath.Base(entries[0]) != updatepolicy.DesiredFileName ||
		filepath.Base(entries[1]) != updatepolicy.UnitRecordFileName {
		t.Fatalf("data-dir writes=%v err=%v", entries, err)
	}
}

func TestAdminUpgradeRefusesDataDirectoryMissingFromUnit(t *testing.T) {
	deps, _, _ := automaticTestDeps(t)
	dataDir := filepath.Join(deps.scope.Path, "unlisted-data")
	if err := os.Mkdir(dataDir, 0755); err != nil {
		t.Fatal(err)
	}
	previous := autoUpdateDepsProvider
	autoUpdateDepsProvider = func() autoUpdateDeps { return deps }
	t.Cleanup(func() { autoUpdateDepsProvider = previous })
	runtime := &nodeRuntime{cfg: &config.Config{Node: config.NodeConfig{DataDir: dataDir}}}
	admin := runtime.adminConfig()
	statusValue, err := admin.UpgradeStatus()
	if err != nil {
		t.Fatal(err)
	}
	// Root never recorded a judgment in this directory, so the node's API
	// reports the unit unchecked.
	status, ok := statusValue.(updatepolicy.Status)
	if !ok || status.DesiredReason != updatepolicy.ReasonUnitUnchecked {
		t.Fatalf("status=%+v", statusValue)
	}
	enabled := true
	if _, err := admin.UpgradePatch(&enabled, nil); !errors.Is(err, api.ErrUpgradeUnitUnchecked) {
		t.Fatalf("patch err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(dataDir, updatepolicy.DesiredFileName)); !os.IsNotExist(err) {
		t.Fatalf("unlisted desired file exists: %v", err)
	}
}

func TestAdminUpgradeRefusesNodeDropInFromRunDirectory(t *testing.T) {
	deps, _, _ := automaticTestDeps(t)
	root := deps.scope.Path
	rootedSystemd := filepath.Join(root, "etc", "systemd", "system")
	if err := os.MkdirAll(rootedSystemd, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(deps.paths.systemdDir, "anvil-a.service"), filepath.Join(rootedSystemd, "anvil-a.service")); err != nil {
		t.Fatal(err)
	}
	deps.paths.systemdDir = rootedSystemd
	deps.unitInfo = newFakeSystemd(rootedSystemd).unitInfo
	dropInDir := filepath.Join(root, "run", "systemd", "system", "anvil-a.service.d")
	if err := os.MkdirAll(dropInDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dropInDir, "override.conf"), []byte("[Service]\nBindPaths=/tmp:/tmp\n"), 0644); err != nil {
		t.Fatal(err)
	}
	previous := autoUpdateDepsProvider
	autoUpdateDepsProvider = func() autoUpdateDeps { return deps }
	t.Cleanup(func() { autoUpdateDepsProvider = previous })
	// Root judges first: the drop-in gives the unit a bind mount, so root
	// refuses it and the node's API repeats root's reason.
	if targets, reasons, err := scanRootAutoServiceTargets(deps); err != nil || len(targets) != 0 || reasons["anvil-a"] != updatepolicy.ReasonUnitUnrecognized {
		t.Fatalf("root targets=%+v reasons=%v err=%v", targets, reasons, err)
	}
	runtime := &nodeRuntime{cfg: &config.Config{Node: config.NodeConfig{DataDir: filepath.Join(root, "data")}}}
	statusValue, err := runtime.adminConfig().UpgradeStatus()
	status, ok := statusValue.(updatepolicy.Status)
	if err != nil || !ok || status.DesiredReason != updatepolicy.ReasonUnitUnrecognized || status.UnitReason != "BindPaths" {
		t.Fatalf("status=%+v err=%v", statusValue, err)
	}
	enabled := true
	var unitErr *api.UpgradeUnitError
	if _, err := runtime.adminConfig().UpgradePatch(&enabled, nil); !errors.Is(err, api.ErrUpgradeUnitUnrecognized) ||
		!errors.As(err, &unitErr) || unitErr.Reason != "BindPaths" {
		t.Fatalf("patch err=%v", err)
	}
}
