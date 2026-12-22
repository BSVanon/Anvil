package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestUpgradeAutoStatusJSONAdviceMatchesAdmin(t *testing.T) {
	deps, release, _ := automaticTestDeps(t)
	migrateDoctorTestUpdatePolicy(t, deps)
	probe := release.Target.tag
	srv := serveDoctorUpgradeTest(t, deps, filepath.Join(deps.scope.Path, "data"), &probe)
	if result := automaticPolicyRun(nil, deps); result.Result != "waiting" {
		t.Fatalf("policy run = %+v, want waiting", result)
	}

	jsonStatus := func() map[string]any {
		return cliJSONValue(t, func() { cmdUpgradeAuto([]string{"status", "--json"}) }).(map[string]any)
	}
	if advice := jsonStatus()["advice"]; advice != nil {
		t.Errorf("CLI advice = %q with readable state, want omitted field", advice)
	}

	// A failed read of the root install state calls for a manual upgrade.
	if err := os.WriteFile(deps.paths.statePath, []byte("{"), 0644); err != nil {
		t.Fatal(err)
	}
	admin := adminRouteValue(t, srv, "test-token", "/admin/upgrade").(map[string]any)
	if admin["advice"] != "run: sudo anvil upgrade" {
		t.Fatalf("GET /admin/upgrade advice = %q", admin["advice"])
	}
	if got := jsonStatus()["advice"]; got != admin["advice"] {
		t.Errorf("CLI advice = %q, API advice = %q", got, admin["advice"])
	}
	if out := captureStdout(t, func() { cmdUpgradeAuto([]string{"status"}) }); strings.Contains(out, "run: sudo anvil upgrade") {
		t.Errorf("text status includes JSON advice: %s", out)
	}
}
