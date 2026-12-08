//go:build linux || darwin || freebsd

package main

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

const secretIdentityTOML = "[node]\nname = \"test-a\"\nmode = \"gateway\"\napi_listen = \"127.0.0.1:9333\"\n\n[api]\nauth_token = \"restored-token\"\n"

// exportSecretTOMLBundle exports a node whose TOML sets a secret and returns
// the bundle path plus a target layout with a plain 0644 TOML to restore onto.
func exportSecretTOMLBundle(t *testing.T) (bundle, target string) {
	t.Helper()
	base := t.TempDir()
	source := filepath.Join(base, "source")
	target = filepath.Join(base, "target")
	bundle = filepath.Join(base, "node.identity")
	wif, _ := testIdentityKey(t)
	writeIdentityLayout(t, source, "a", "gateway", wif, true)
	if err := os.WriteFile(filepath.Join(source, "node-a.toml"), []byte(secretIdentityTOML), 0o640); err != nil {
		t.Fatal(err)
	}
	identityConfigRoot = source
	if _, err := exportIdentity(identityExportOptions{Out: bundle, Node: "a"}, []byte(testIdentityPassphrase)); err != nil {
		t.Fatal(err)
	}
	oldWIF, _ := testIdentityKey(t)
	writeIdentityLayout(t, target, "a", "gateway", oldWIF, true)
	identityConfigRoot = target
	return bundle, target
}

// A restore must not undo the 0640 that doctor gives a TOML holding a secret,
// and the file takes the anvil group through the same owner lookup the sites
// file uses.
func TestIdentityRestoreKeepsASecretTOMLPrivate(t *testing.T) {
	installIdentityTestSeams(t)
	bundle, target := exportSecretTOMLBundle(t)
	lookedUp := 0
	original := identitySitesOwner
	identitySitesOwner = func() (identityOwner, error) { lookedUp++; return original() }
	if _, err := importIdentity(identityImportOptions{Bundle: bundle, Yes: true}, []byte(testIdentityPassphrase), nil, discardIdentityOutput()); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(filepath.Join(target, "node-a.toml"))
	if err != nil || info.Mode().Perm() != 0o640 {
		t.Fatalf("restored node TOML mode = %v, err = %v; want 0640", info.Mode().Perm(), err)
	}
	if lookedUp == 0 {
		t.Fatal("the restored secret TOML never took the anvil group owner")
	}
}

func TestIdentityRestoreKeepsAPlainTOMLReadable(t *testing.T) {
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
	writeIdentityLayout(t, target, "a", "gateway", oldWIF, true)
	identityConfigRoot = target
	if _, err := importIdentity(identityImportOptions{Bundle: bundle, Yes: true}, []byte(testIdentityPassphrase), nil, discardIdentityOutput()); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(filepath.Join(target, "node-a.toml")); err != nil || info.Mode().Perm() != 0o644 {
		t.Fatalf("plain node TOML mode = %v, err = %v; want 0644", info.Mode().Perm(), err)
	}
}

func TestIdentityRestoreWithoutAnvilGroupLeavesTheSecretTOMLUnchanged(t *testing.T) {
	installIdentityTestSeams(t)
	bundle, target := exportSecretTOMLBundle(t)
	before, err := os.ReadFile(filepath.Join(target, "node-a.toml"))
	if err != nil {
		t.Fatal(err)
	}
	identitySitesOwner = func() (identityOwner, error) { return identityOwner{}, errors.New("no anvil group") }
	_, importErr := importIdentity(identityImportOptions{Bundle: bundle, Yes: true}, []byte(testIdentityPassphrase), nil, discardIdentityOutput())
	if importErr == nil {
		t.Fatal("a restore that cannot set the anvil group must fail")
	}
	after, err := os.ReadFile(filepath.Join(target, "node-a.toml"))
	if err != nil || string(after) != string(before) {
		t.Fatalf("the node TOML changed after a failed restore: %v", err)
	}
	if info, _ := os.Stat(filepath.Join(target, "node-a.toml")); info.Mode().Perm() != 0o644 {
		t.Fatalf("mode = %v after a failed restore", info.Mode().Perm())
	}
}
