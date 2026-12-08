//go:build linux || darwin

package updatepolicy

import (
	"os"
	"testing"
	"time"
)

// A data directory root of mode 0700, which is what a node's data directory
// is once it is owner-only, still meets the safe-directory rule: owned by the
// daemon uid, with no group or other write bit. Both readers must work on it.
func TestDesiredPolicyReadsOnOwnerOnlyDataDirectory(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	scope := RootScope{Path: dir, UID: os.Geteuid()}
	now := time.Now().UTC().Truncate(time.Second)
	want := Desired{Enabled: true, DelaySeconds: 86400, Generation: 3, UpdatedAt: now.Unix()}
	// The root-side writer leaves a 0644 file, as it does in production.
	if err := scope.WriteDesired(dir, want, os.Geteuid(), os.Getegid(), now); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(dir)
	if err != nil || info.Mode().Perm() != 0700 {
		t.Fatalf("data directory mode = %v, err = %v; the writer must not change it", info.Mode().Perm(), err)
	}
	rootRead, reason, err := scope.ReadDesired(dir, os.Geteuid(), now)
	if err != nil || reason != ReasonValid || rootRead != want {
		t.Fatalf("root-side read = %+v, %q, %v", rootRead, reason, err)
	}
	daemonRead, reason, err := ReadDaemonDesired(dir, now)
	if err != nil || reason != ReasonValid || daemonRead != want {
		t.Fatalf("daemon read = %+v, %q, %v", daemonRead, reason, err)
	}
	// The daemon's own update works too, and the root-side reader sees it.
	disabled := false
	updated, err := UpdateDesired(dir, &disabled, nil, now)
	if err != nil {
		t.Fatal(err)
	}
	if after, reason, err := scope.ReadDesired(dir, os.Geteuid(), now); err != nil || reason != ReasonValid || after != updated {
		t.Fatalf("root-side read after the daemon update = %+v, %q, %v", after, reason, err)
	}
}
