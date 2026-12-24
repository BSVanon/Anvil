package main

import (
	"io"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"testing"
)

// captureStderr returns what fn wrote to standard error.
func captureStderr(t *testing.T, fn func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stderr
	os.Stderr = w
	func() {
		defer func() { os.Stderr = old }()
		fn()
	}()
	_ = w.Close()
	raw, _ := io.ReadAll(r)
	return string(raw)
}

// The ownership walk names a hard-linked file it left alone once per deploy
// run, however many walks (the preflight's and the plan's) meet it: the call
// in chownRecursive must go through the run's record, not report directly.
func TestChownRecursiveNamesALinkedFileOncePerRun(t *testing.T) {
	alt := otherGroup(t)
	account, err := user.Current()
	if err != nil {
		t.Skip(err)
	}
	tree := filepath.Join(t.TempDir(), "data")
	linked := filepath.Join(tree, "wallet", "linked")
	write(t, linked)
	if err := os.Link(linked, filepath.Join(tree, "wallet", "other-link")); err != nil {
		t.Skip(err)
	}
	// The file is in a group the walk will not give it back to, so it is left
	// alone for its links.
	if err := os.Chown(linked, -1, alt); err != nil {
		t.Skip(err)
	}
	saved := deployLinkedFiles
	deployLinkedFiles = nil
	t.Cleanup(func() { deployLinkedFiles = saved })

	var errs []error
	out := captureStderr(t, func() {
		errs = append(errs, chownRecursive(filepath.Join(tree, "wallet"), account.Username)) // the preflight's walk
		errs = append(errs, chownRecursive(tree, account.Username))                          // the plan's walk
	})
	for _, err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if n := strings.Count(out, "linked has several hard links"); n != 1 {
		t.Fatalf("the linked file was named %d times, want 1:\n%s", n, out)
	}
}
