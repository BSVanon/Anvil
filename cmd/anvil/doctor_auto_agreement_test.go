package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/updatepolicy"
)

func TestPoliciesAgreeComparesOnlyEnabledAndDelay(t *testing.T) {
	a := autoPolicyCandidate{Desired: updatepolicy.Desired{Enabled: true, DelaySeconds: 86400, Generation: 4, UpdatedAt: 100}}
	later := autoPolicyCandidate{Desired: updatepolicy.Desired{Enabled: true, DelaySeconds: 86400, Generation: 9, UpdatedAt: 900}}
	off := autoPolicyCandidate{Desired: updatepolicy.Desired{Enabled: false, DelaySeconds: 86400, Generation: 4, UpdatedAt: 100}}
	slower := autoPolicyCandidate{Desired: updatepolicy.Desired{Enabled: true, DelaySeconds: 5, Generation: 4, UpdatedAt: 100}}
	if !policiesAgree([]autoPolicyCandidate{a, later}) {
		t.Fatal("files differing only in generation and updated_at were reported as disagreeing")
	}
	if policiesAgree([]autoPolicyCandidate{a, off}) || policiesAgree([]autoPolicyCandidate{a, slower}) {
		t.Fatal("files differing in enabled or delay were reported as agreeing")
	}
}

// After a change on one node of a multi-node box, the files agree on on/off and
// delay: no issue, a neutral notice naming the node whose file is in effect.
func TestDoctorNodeAgreementNamesEffectiveNodeWhenOnlyGenerationDiffers(t *testing.T) {
	deps := healthyDoctorAutoDeps(t)
	dataB := filepath.Join(filepath.Dir(deps.paths.systemdDir), "data-b")
	addAutoTestUnit(t, deps.paths.systemdDir, "anvil-b", dataB)
	targets, _, _ := scanRootAutoServiceTargets(deps)
	writeTargetDesired(t, targets[1], updatepolicy.Desired{Enabled: true, DelaySeconds: 86400, Generation: 5, UpdatedAt: deps.now().Unix() + 60})

	var agreement []doctorAutoCheck
	for _, check := range doctorAutomaticUpdateChecks(deps, false) {
		if check.Name == "automatic-update node agreement" {
			agreement = append(agreement, check)
		}
	}
	if len(agreement) != 2 || !agreement[0].Healthy {
		t.Fatalf("agreement checks = %+v, want a healthy check and a notice", agreement)
	}
	notice := agreement[1]
	if !notice.Notice || !strings.Contains(notice.Message, "anvil-b") || strings.Contains(notice.Message, "disagree") {
		t.Fatalf("notice = %+v, want a neutral message naming anvil-b", notice)
	}
}

func TestDoctorNodeAgreementNamesEffectiveNodeOnRealDisagreement(t *testing.T) {
	deps := healthyDoctorAutoDeps(t)
	dataB := filepath.Join(filepath.Dir(deps.paths.systemdDir), "data-b")
	addAutoTestUnit(t, deps.paths.systemdDir, "anvil-b", dataB)
	targets, _, _ := scanRootAutoServiceTargets(deps)
	writeTargetDesired(t, targets[1], updatepolicy.Desired{Enabled: false, DelaySeconds: 86400, Generation: 5, UpdatedAt: deps.now().Unix() + 60})
	for _, check := range doctorAutomaticUpdateChecks(deps, false) {
		if check.Name == "automatic-update node agreement" {
			if check.Healthy || !strings.Contains(check.Message, "anvil-b") {
				t.Fatalf("check = %+v, want an issue naming anvil-b", check)
			}
			return
		}
	}
	t.Fatal("no node agreement check")
}

// A desired file cut off after its opening brace reports a parse error.
func TestDesiredFileThatDoesNotParseReportsAParseError(t *testing.T) {
	for _, raw := range []string{"{", "{\n", "{\"enabled\":", "{\"enabled\""} {
		_, err := updatepolicy.ParseDesired([]byte(raw), time.Now())
		if err == nil || !strings.Contains(err.Error(), "parse error") || strings.Contains(err.Error(), "invalid field name") {
			t.Fatalf("ParseDesired(%q) error = %v, want a parse error", raw, err)
		}
	}
	deps := healthyDoctorAutoDeps(t)
	targets, _, _ := scanRootAutoServiceTargets(deps)
	if err := os.WriteFile(filepath.Join(targets[0].DataDir, updatepolicy.DesiredFileName), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, _, err := deps.scope.ReadDesired(targets[0].DataDir, targets[0].UID, deps.now())
	if err == nil || !strings.Contains(err.Error(), "parse error") {
		t.Fatalf("ReadDesired error = %v, want a parse error", err)
	}
}
