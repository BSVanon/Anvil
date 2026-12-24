//go:build unix

package main

import (
	"flag"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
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

var snapshotReleasePattern = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+$`)

// checkSnapshotRelease accepts a release for -update-settable-keys: a plain
// MAJOR.MINOR.PATCH string (no path parts, no "v"), not below the build version.
func checkSnapshotRelease(release, build string) error {
	if !snapshotReleasePattern.MatchString(release) {
		return fmt.Errorf("-update-settable-keys wants a version such as 3.10.2, got %q", release)
	}
	if !versionNewerOrEqual(release, build) {
		return fmt.Errorf("release %s is below this build (%s): its snapshot is never rewritten", release, build)
	}
	return nil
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
// A release below the version of this build is never rewritten (its file is
// what that release knew); the build's own release may be, so a key added after
// the version bump can still be recorded. The value is a version string only,
// checked before it becomes part of a path.
func TestSettableKeySnapshotIsCurrent(t *testing.T) {
	live := strings.Join(currentSettableKeys(), "\n") + "\n"
	if release := *updateSettableKeys; release != "" {
		if err := checkSnapshotRelease(release, anvilversion.Version); err != nil {
			t.Fatal(err)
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

// The snapshot step takes a plain version at or above the build's, and nothing
// that could leave testdata.
func TestCheckSnapshotReleaseAcceptsOnlyAVersionNotBelowTheBuild(t *testing.T) {
	for release, ok := range map[string]bool{
		"3.10.2": true, "3.10.1": true, "3.11.0": true, "4.0.0": true,
		"3.10.0": false, "3.9.9": false,
		"../x": false, "../../etc/x": false, "3.10.2/../../x": false, "/abs": false,
		"3.10.2/": false, "v3.10.2": false, "3.10": false, "3.10.2.1": false,
		"3.10.2\n": false, "": false, "3.10.x": false,
	} {
		err := checkSnapshotRelease(release, "3.10.1")
		if (err == nil) != ok {
			t.Errorf("checkSnapshotRelease(%q, 3.10.1) = %v, want ok=%v", release, err, ok)
		}
	}
	// After the version bump the build's own release is rewritable and the one
	// before it is not.
	if err := checkSnapshotRelease("3.10.2", "3.10.2"); err != nil {
		t.Errorf("the build's own release was refused: %v", err)
	}
	if err := checkSnapshotRelease("3.10.1", "3.10.2"); err == nil {
		t.Error("a release below the build was accepted")
	}
}

// upgradeWarnPinProblem reads upgrade.go through the parser and returns what is
// wrong with the placement of the downgrade warning, or "": cmdUpgrade calls
// warnDowngradeOverlay inside `if !versionNewerOrEqual(latest, current)`, that
// guard comes after the `if !upgradeVersionAllowed(...)` check and before the
// first assertRoot() call of the function body.
func upgradeWarnPinProblem(t *testing.T, src string) string {
	t.Helper()
	parsed, err := parser.ParseFile(token.NewFileSet(), "upgrade.go", src, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, decl := range parsed.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Name.Name != "cmdUpgrade" || fn.Body == nil {
			continue
		}
		allowed, guard, assert := -1, -1, -1
		for i, stmt := range fn.Body.List {
			switch s := stmt.(type) {
			case *ast.IfStmt:
				if not, ok := s.Cond.(*ast.UnaryExpr); ok && not.Op == token.NOT {
					if call, ok := not.X.(*ast.CallExpr); ok {
						switch callName(call) {
						case "upgradeVersionAllowed":
							allowed = i
						case "versionNewerOrEqual":
							if identArgs(call, "latest", "current") && blockCalls(s.Body, "warnDowngradeOverlay") && guard < 0 {
								guard = i
							}
						}
					}
				}
			case *ast.ExprStmt:
				if call, ok := s.X.(*ast.CallExpr); ok && callName(call) == "assertRoot" && assert < 0 {
					assert = i
				}
			}
		}
		switch {
		case guard < 0:
			return "cmdUpgrade has no `if !versionNewerOrEqual(latest, current)` that calls warnDowngradeOverlay"
		case allowed < 0 || allowed > guard:
			return "the warning does not come after the upgradeVersionAllowed check"
		case assert < 0 || assert < guard:
			return "the warning does not come before assertRoot()"
		}
		return ""
	}
	return "cmdUpgrade not found"
}

func callName(call *ast.CallExpr) string {
	switch fun := call.Fun.(type) {
	case *ast.Ident:
		return fun.Name
	case *ast.SelectorExpr:
		return fun.Sel.Name
	}
	return ""
}

func identArgs(call *ast.CallExpr, names ...string) bool {
	if len(call.Args) != len(names) {
		return false
	}
	for i, arg := range call.Args {
		if id, ok := arg.(*ast.Ident); !ok || id.Name != names[i] {
			return false
		}
	}
	return true
}

func blockCalls(block *ast.BlockStmt, name string) bool {
	for _, stmt := range block.List {
		if es, ok := stmt.(*ast.ExprStmt); ok {
			if call, ok := es.X.(*ast.CallExpr); ok && callName(call) == name {
				return true
			}
		}
	}
	return false
}

// The manual upgrade warns before it installs: removing the call, moving it
// after assertRoot(), or taking it out of the downgrade guard fails here, and a
// reformatted guard line does not.
func TestManualUpgradeWarnsOfTheOverlayBeforeADowngrade(t *testing.T) {
	raw, err := os.ReadFile("upgrade.go")
	if err != nil {
		t.Fatal(err)
	}
	src := string(raw)
	if problem := upgradeWarnPinProblem(t, src); problem != "" {
		t.Fatal(problem)
	}
	call := "\t\twarnDowngradeOverlay(os.Stdout, productionAutoUpdateDeps(), latest)\n"
	guard := "\tif !versionNewerOrEqual(latest, current) {\n"
	for name, mutated := range map[string]string{
		"call removed":        strings.Replace(src, call, "", 1),
		"call after assert":   strings.Replace(strings.Replace(src, call, "", 1), "\tassertRoot()\n", "\tassertRoot()\n\twarnDowngradeOverlay(os.Stdout, productionAutoUpdateDeps(), latest)\n", 1),
		"call outside guard":  strings.Replace(src, guard+call+"\t}\n", guard+"\t}\n"+call, 1),
		"guard condition off": strings.Replace(src, guard, "\tif versionNewerOrEqual(latest, current) {\n", 1),
		"guard before check":  strings.Replace(strings.Replace(src, guard+call+"\t}\n", "", 1), "\tif !upgradeVersionAllowed(", guard+call+"\t}\n\tif !upgradeVersionAllowed(", 1),
	} {
		if mutated == src {
			t.Fatalf("%s: the mutation did not change upgrade.go; update this test with the code", name)
		}
		if upgradeWarnPinProblem(t, mutated) == "" {
			t.Errorf("%s: the pin still passes", name)
		}
	}
	reformatted := strings.Replace(src, guard, "\tif !versionNewerOrEqual(\n\t\tlatest,\n\t\tcurrent,\n\t) {\n", 1)
	if reformatted == src {
		t.Fatal("the reformat did not change upgrade.go")
	}
	if problem := upgradeWarnPinProblem(t, reformatted); problem != "" {
		t.Errorf("a reformatted guard fails the pin: %s", problem)
	}
}
