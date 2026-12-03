package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/BSVanon/Anvil/internal/updatepolicy"
)

// The two-node sequence: `auto on` writes node A, fails on node B, and never
// installs the scheduler units; doctor remediation then runs on the partial
// install. A's choice must stay in control, B is written off, and doctor
// names B.
func TestPartialAutoOnThenDoctorKeepsOperatorChoiceAndNamesMissingNode(t *testing.T) {
	deps, _, _ := automaticTestDeps(t)
	dataB := filepath.Join(deps.scope.Path, "data-b")
	addAutoTestUnit(t, deps.paths.systemdDir, "anvil-b", dataB)
	if err := os.Chmod(dataB, 0777); err != nil {
		t.Fatal(err)
	}
	if _, err := enableAutomaticUpdates(defaultAutoUpdateDelay, deps); err == nil {
		t.Fatal("auto on succeeded with an unsafe node directory")
	}
	if err := os.Chmod(dataB, 0755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{autoServiceName, autoTimerName} {
		if _, err := os.Stat(filepath.Join(deps.paths.systemdDir, name)); !os.IsNotExist(err) {
			t.Fatalf("%s exists after the partial write: %v", name, err)
		}
	}
	candidates, reasons := readAutomaticPolicies(deps)
	if len(candidates) != 1 || candidates[0].Target.Service != "anvil-a" || !candidates[0].Desired.Enabled || reasons["anvil-b"] != updatepolicy.ReasonMissing {
		t.Fatalf("before remediation candidates=%+v reasons=%v", candidates, reasons)
	}
	operatorChoice := candidates[0].Desired

	checks := doctorAutomaticUpdateRemediation(deps)
	if len(checks) != 1 || !checks[0].Notice || checks[0].Message != missingDesiredMessage([]string{"anvil-b"}, updatepolicy.Desired{}) {
		t.Fatalf("remediation checks=%+v", checks)
	}
	candidates, reasons = readAutomaticPolicies(deps)
	if len(candidates) != 2 || reasons["anvil-a"] != updatepolicy.ReasonValid || reasons["anvil-b"] != updatepolicy.ReasonValid {
		t.Fatalf("after remediation candidates=%+v reasons=%v", candidates, reasons)
	}
	for _, candidate := range candidates {
		switch candidate.Target.Service {
		case "anvil-a":
			if candidate.Desired != operatorChoice {
				t.Fatalf("anvil-a desired=%+v want=%+v", candidate.Desired, operatorChoice)
			}
		case "anvil-b":
			if candidate.Desired.Enabled || candidate.Desired.UpdatedAt >= operatorChoice.UpdatedAt {
				t.Fatalf("anvil-b desired=%+v", candidate.Desired)
			}
		}
	}
	effective, ok := effectiveAutomaticPolicy(candidates)
	if !ok || effective.Target.Service != "anvil-a" || !effective.Desired.Enabled {
		t.Fatalf("effective=%+v ok=%v", effective, ok)
	}
	if healthy, err := automaticUnitsHealthy(deps); err != nil || !healthy {
		t.Fatalf("units healthy=%v err=%v", healthy, err)
	}
	observed, reason, _ := deps.scope.ReadObserved(deps.paths.observedPath)
	if reason != "" || observed.Outcome != "waiting_delay" || observed.Effective.SourceService != "anvil-a" {
		t.Fatalf("observed=%+v reason=%s", observed, reason)
	}
}
