//go:build linux || darwin || freebsd

package main

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestIdentityImportPreservesDeployedOwners(t *testing.T) {
	installIdentityTestSeams(t)
	base := t.TempDir()
	source, target := filepath.Join(base, "source"), filepath.Join(base, "target")
	bundle := filepath.Join(base, "node.identity")
	wif, _ := testIdentityKey(t)
	writeIdentityLayout(t, source, "a", "gateway", wif, true)
	identityConfigRoot = source
	if _, err := exportIdentity(identityExportOptions{Out: bundle, Node: "a"}, []byte(testIdentityPassphrase)); err != nil {
		t.Fatal(err)
	}
	oldWIF, _ := testIdentityKey(t)
	old := writeIdentityLayout(t, target, "a", "gateway", oldWIF, true)
	wantOwners := make(map[string][2]uint32, len(old))
	for name := range old {
		info, err := os.Stat(filepath.Join(target, name))
		if err != nil {
			t.Fatal(err)
		}
		stat := info.Sys().(*syscall.Stat_t)
		wantOwners[name] = [2]uint32{stat.Uid, stat.Gid}
	}
	identityConfigRoot = target
	if _, err := importIdentity(identityImportOptions{Bundle: bundle, Yes: true}, []byte(testIdentityPassphrase), nil, discardIdentityOutput()); err != nil {
		t.Fatal(err)
	}
	for name, want := range wantOwners {
		info, err := os.Stat(filepath.Join(target, name))
		if err != nil {
			t.Errorf("%s stat: %v", name, err)
			continue
		}
		stat := info.Sys().(*syscall.Stat_t)
		if got := [2]uint32{stat.Uid, stat.Gid}; got != want {
			t.Errorf("%s owner = %v; want deployed owner %v", name, got, want)
		}
	}
}
