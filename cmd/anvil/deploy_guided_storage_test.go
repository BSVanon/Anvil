package main

import (
	"bufio"
	"bytes"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func withGuidedDiskFree(t *testing.T, free int64) {
	t.Helper()
	old := guidedDiskFree
	guidedDiskFree = func(string) (int64, error) { return free, nil }
	t.Cleanup(func() { guidedDiskFree = old })
}

func runGuidedStorage(t *testing.T, env map[string]string, input string, assignments []string) (deployOptions, string, error) {
	t.Helper()
	out := &bytes.Buffer{}
	deps := guidedDeps{in: bufio.NewReader(strings.NewReader(input)), out: out, env: mapEnv(env), terminal: true}
	options := deployOptions{dataBase: t.TempDir(), nodes: "a", setAssignments: assignments}
	got, err := askGuidedStorage(deps, options)
	return got, out.String(), err
}

const (
	guidedStorageQuestion = "Rent out storage on this server? Files are kept until they expire, then deleted."
	guidedStorageGiB      = int64(1) << 30
)

// The guided install asks the two storage questions in the agreed wording,
// suggests half the free disk, and turns the answers into storage settings.
// A size that is not a size, or one over the free disk, is refused and asked
// again.
func TestGuidedStorageInstallPrompt(t *testing.T) {
	withGuidedDiskFree(t, 800*guidedStorageGiB)

	for _, input := range []string{"\n", "n\n", "no\n", "maybe\n"} {
		got, out, err := runGuidedStorage(t, nil, input, nil)
		if err != nil || len(got.setAssignments) != 0 || !strings.Contains(out, guidedStorageQuestion) || strings.Contains(out, "How much disk") {
			t.Fatalf("answer %q: assignments %v err %v output %q, want storage left off", input, got.setAssignments, err, out)
		}
	}

	got, out, err := runGuidedStorage(t, nil, "y\n\n", []string{"api.rate_limit=77"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "How much disk may storage use? This server has 800.0G free. Suggested: 400.0G.") {
		t.Fatalf("size question = %q", out)
	}
	want := []string{"api.rate_limit=77", "storage.enabled=true", "storage.max_bytes=429496729600"}
	if !reflect.DeepEqual(got.setAssignments, want) {
		t.Fatalf("default size assignments = %v, want %v", got.setAssignments, want)
	}

	got, out, err = runGuidedStorage(t, nil, "YES\nlots\n2000G\n100G\n", nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, `"lots" is not a size`) || !strings.Contains(out, "more than this disk can hold") {
		t.Fatalf("refusals not shown: %q", out)
	}
	if want := []string{"storage.enabled=true", "storage.max_bytes=107374182400"}; !reflect.DeepEqual(got.setAssignments, want) {
		t.Fatalf("assignments after refusals = %v, want %v", got.setAssignments, want)
	}

	if _, _, err := runGuidedStorage(t, nil, "y\n", nil); err == nil {
		t.Fatal("a terminal closed mid-question was not an error")
	}
}

// An unattended install, or one whose --set already names a storage key,
// asks nothing: --set decides.
func TestGuidedStorageAsksNothingWhenSetDecides(t *testing.T) {
	withGuidedDiskFree(t, 800*guidedStorageGiB)
	for _, tc := range []struct {
		env         map[string]string
		assignments []string
	}{
		{map[string]string{"ANVIL_UNATTENDED": "1"}, nil},
		{map[string]string{"ANVIL_UNATTENDED": "1"}, []string{"storage.enabled=true", "storage.max_bytes=1048576"}},
		{nil, []string{"storage.enabled=false"}},
	} {
		got, out, err := runGuidedStorage(t, tc.env, "", tc.assignments)
		if err != nil || out != "" || !reflect.DeepEqual(got.setAssignments, tc.assignments) {
			t.Fatalf("%v %v: output %q assignments %v err %v, want nothing asked", tc.env, tc.assignments, out, got.setAssignments, err)
		}
	}
}

// The guided answers become the written config, and the cap is checked
// against the disk again when the plan is resolved (as for --set).
func TestGuidedStorageAnswersReachThePlan(t *testing.T) {
	withGuidedDiskFree(t, 800*guidedStorageGiB)
	got, _, err := runGuidedStorage(t, nil, "y\n1M\n", nil)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	plan, err := resolveDeployPlan("standard", "a", dir, filepath.Join(dir, "data"), dir, "", "node", "https://node.invalid", "", gatewayDeployArgs{}, got.setAssignments)
	if err != nil {
		t.Fatal(err)
	}
	assertContainsAll(t, "planned config", plan.configContent, []string{"[storage]", "enabled = true", "max_bytes = 1048576"})
}
