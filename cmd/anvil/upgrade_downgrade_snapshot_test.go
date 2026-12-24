//go:build unix

package main

import (
	"flag"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	anvilversion "github.com/BSVanon/Anvil/internal/version"
)

// updateSettableKeys is the snapshot step: with a release number it writes
// testdata/settable_keys_v<release>.txt from this build's settable keys.
var updateSettableKeys = flag.String("update-settable-keys", "", "write the settable-key snapshot of this release (for example 3.10.2)")

func snapshotPath(release string) string {
	return filepath.Join("testdata", "settable_keys_v"+release+".txt")
}

func newestSnapshotRelease(t *testing.T) string {
	t.Helper()
	newest := ""
	for release := range settableKeysByRelease() {
		if newest == "" || !versionNewerOrEqual(newest, release) {
			newest = release
		}
	}
	if newest == "" {
		t.Fatal("no settable-key snapshot is committed")
	}
	return newest
}

// The snapshot step. A new settable key, or a new release, fails here until
// the snapshot of the release that adds it is generated:
//
//	go test ./cmd/anvil -run TestSettableKeySnapshotIsCurrent -update-settable-keys=<release>
//
// A release already shipped (at or below the version of this build) is never
// rewritten: its file is what that release knew.
func TestSettableKeySnapshotIsCurrent(t *testing.T) {
	live := strings.Join(currentSettableKeys(), "\n") + "\n"
	if release := *updateSettableKeys; release != "" {
		if versionNewerOrEqual(anvilversion.Version, release) {
			t.Fatalf("release %s is already shipped (this build is %s): its snapshot is never rewritten", release, anvilversion.Version)
		}
		if err := os.WriteFile(snapshotPath(release), []byte(live), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Logf("wrote %s", snapshotPath(release))
		return
	}
	newest := newestSnapshotRelease(t)
	if !versionNewerOrEqual(newest, anvilversion.Version) {
		t.Fatalf("the newest snapshot (%s) is older than this build (%s): generate the snapshot of this release with -update-settable-keys=<release>", newest, anvilversion.Version)
	}
	got := settableKeysByRelease()[newest]
	sort.Strings(got)
	if strings.Join(got, "\n")+"\n" != live {
		t.Fatalf("the settable keys of this build differ from the snapshot of %s: if a key was added, generate the snapshot of the release that adds it:\n  go test ./cmd/anvil -run TestSettableKeySnapshotIsCurrent -update-settable-keys=<release>\nlive:\n%s", newest, live)
	}
}

// Every release ships the keys of the one before it: a key a snapshot lists
// is never missing from the next one.
func TestSettableKeySnapshotsOnlyGrow(t *testing.T) {
	byRelease := settableKeysByRelease()
	var releases []string
	for release := range byRelease {
		releases = append(releases, release)
	}
	sort.Slice(releases, func(i, j int) bool { return !versionNewerOrEqual(releases[i], releases[j]) })
	for i := 1; i < len(releases); i++ {
		later := map[string]bool{}
		for _, key := range byRelease[releases[i]] {
			later[key] = true
		}
		for _, key := range byRelease[releases[i-1]] {
			if !later[key] {
				t.Errorf("%s was settable in %s and is not in %s", key, releases[i-1], releases[i])
			}
		}
	}
}

// What a target does not know is derived from the snapshots, whatever the
// target's own form.
func TestKeysUnknownToReleaseFollowTheSnapshots(t *testing.T) {
	newest := newestSnapshotRelease(t)
	added := map[string]bool{}
	for _, key := range keysAddedAfter("3.10.1") {
		added[key] = true
	}
	if len(added) == 0 {
		t.Skip("no key was added after 3.10.1")
	}
	for _, target := range []string{"v3.10.1", "3.10.1", "v3.9.9"} {
		unknown := keysUnknownToRelease(target)
		for key := range added {
			if !unknown[key] {
				t.Errorf("target %s: %s is not reported unknown", target, key)
			}
		}
		if unknown["mesh.closed"] {
			t.Errorf("target %s: a key every release knows is reported", target)
		}
	}
	for _, target := range []string{"v" + newest, "v99.0.0"} {
		if unknown := keysUnknownToRelease(target); len(unknown) != 0 {
			t.Errorf("target %s knows every key of this build, got %v", target, unknown)
		}
	}
}

func keysAddedAfter(release string) []string {
	known := map[string]bool{}
	for _, key := range settableKeysByRelease()[release] {
		known[key] = true
	}
	var added []string
	for _, key := range currentSettableKeys() {
		if !known[key] {
			added = append(added, key)
		}
	}
	return added
}

// calledIn returns the names of every function or method the declaration
// funcName of file calls.
func calledIn(t *testing.T, file, funcName string) map[string]bool {
	t.Helper()
	parsed, err := parser.ParseFile(token.NewFileSet(), file, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	called := map[string]bool{}
	for _, decl := range parsed.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Name.Name != funcName {
			continue
		}
		ast.Inspect(fn, func(node ast.Node) bool {
			if call, ok := node.(*ast.CallExpr); ok {
				switch fun := call.Fun.(type) {
				case *ast.Ident:
					called[fun.Name] = true
				case *ast.SelectorExpr:
					called[fun.Sel.Name] = true
				}
			}
			return true
		})
		return called
	}
	t.Fatalf("%s has no function %s", file, funcName)
	return nil
}

// The manual upgrade warns before it installs: removing the call from
// cmdUpgrade, or the downgrade condition that guards it, fails here.
func TestManualUpgradeWarnsOfTheOverlayBeforeADowngrade(t *testing.T) {
	if !calledIn(t, "upgrade.go", "cmdUpgrade")["warnDowngradeOverlay"] {
		t.Fatal("cmdUpgrade no longer calls warnDowngradeOverlay")
	}
	raw, err := os.ReadFile("upgrade.go")
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	call := strings.Index(text, "warnDowngradeOverlay(")
	guard := strings.LastIndex(text[:call], "if !versionNewerOrEqual(latest, current) {")
	assert := strings.Index(text, "assertRoot()")
	if guard < 0 || call-guard > 80 || assert < call {
		t.Fatal("the warning is not guarded by the downgrade check, or does not come before assertRoot and the install")
	}
}
