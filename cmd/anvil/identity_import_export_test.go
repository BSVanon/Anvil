package main

import (
	"bytes"
	"encoding/binary"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestIdentityExportImportRoundTripAndBackups(t *testing.T) {
	installIdentityTestSeams(t)
	base := t.TempDir()
	source, target := filepath.Join(base, "source"), filepath.Join(base, "target")
	bundle := filepath.Join(base, "node.identity")
	wif, _ := testIdentityKey(t)
	want := writeIdentityLayout(t, source, "a", "gateway", wif, true)
	identityConfigRoot = source
	if _, err := exportIdentity(identityExportOptions{Out: bundle, Node: "a"}, []byte(testIdentityPassphrase)); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(bundle); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("export mode: info=%v err=%v", info, err)
	}
	oldWIF, _ := testIdentityKey(t)
	old := writeIdentityLayout(t, target, "a", "gateway", oldWIF, true)
	oldOwners := make(map[string][2]uint32)
	for name := range old {
		info, err := os.Stat(filepath.Join(target, name))
		if err != nil {
			t.Fatal(err)
		}
		stat := info.Sys().(*syscall.Stat_t)
		oldOwners[name] = [2]uint32{stat.Uid, stat.Gid}
	}
	identityConfigRoot = target
	result, err := importIdentity(identityImportOptions{Bundle: bundle, Yes: true}, []byte(testIdentityPassphrase), nil, discardIdentityOutput())
	if err != nil {
		t.Fatal(err)
	}
	assertIdentityFilesEqual(t, target, want)
	for name, wantMode := range map[string]os.FileMode{"node-a.env": 0o600, "node-a.toml": 0o644, "gateway-sites.conf": 0o640} {
		info, err := os.Stat(filepath.Join(target, name))
		if err != nil {
			t.Errorf("%s stat: %v", name, err)
			continue
		}
		if info.Mode().Perm() != wantMode {
			t.Errorf("%s mode = %v; want %v", name, info.Mode().Perm(), wantMode)
		}
		stat := info.Sys().(*syscall.Stat_t)
		if got := [2]uint32{stat.Uid, stat.Gid}; got != oldOwners[name] {
			t.Errorf("%s owner = %v; want deployed owner %v", name, got, oldOwners[name])
		}
	}
	if len(result.Backups) != 3 {
		t.Fatalf("backups = %v", result.Backups)
	}
	for _, backup := range result.Backups {
		info, err := os.Stat(backup)
		if err != nil || info.Mode().Perm() != 0o600 {
			t.Errorf("backup %s mode/info: %v %v", backup, info, err)
		}
		baseName := strings.Split(filepath.Base(backup), ".replaced-")[0]
		got, err := os.ReadFile(backup)
		if err != nil || !bytes.Equal(got, old[baseName]) {
			t.Errorf("backup %s did not retain old bytes", backup)
		}
	}
}

func TestIdentityImportRejectionsWriteNothing(t *testing.T) {
	installIdentityTestSeams(t)
	base := t.TempDir()
	source, target := filepath.Join(base, "source"), filepath.Join(base, "target")
	baseBundle := filepath.Join(base, "base.identity")
	exportIdentityTestBundle(t, source, baseBundle, "a")
	targetWIF, _ := testIdentityKey(t)
	want := writeIdentityLayout(t, target, "a", "gateway", targetWIF, true)

	makeCopy := func(name string) string {
		t.Helper()
		raw, err := os.ReadFile(baseBundle)
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(base, name+".identity")
		if err := os.WriteFile(path, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	unknown := makeCopy("unknown")
	mutateIdentityRaw(t, unknown, func(raw []byte) { binary.BigEndian.PutUint16(raw[8:10], 42) })
	badKDF := makeCopy("bad-kdf")
	mutateIdentityRaw(t, badKDF, func(raw []byte) { binary.BigEndian.PutUint32(raw[14:18], 1024*1024) })
	flipped := makeCopy("flipped")
	mutateIdentityRaw(t, flipped, func(raw []byte) { raw[len(raw)-1] ^= 0x80 })
	escape := makeCopy("escape")
	rewriteIdentityBundle(t, escape, func(p *identityPayload) { p.Files[0].Path = "/etc/anvil/../outside" })
	mismatch := makeCopy("mismatch")
	rewriteIdentityBundle(t, mismatch, func(p *identityPayload) { p.IdentityPub = strings.Repeat("0", len(p.IdentityPub)) })
	mode := makeCopy("mode")
	rewriteIdentityBundle(t, mode, func(p *identityPayload) {
		p.Mode = "standard"
		for i := range p.Files {
			if p.Files[i].Path == canonicalIdentityConfigPath(p.Node) {
				p.Files[i].Contents = bytes.Replace(p.Files[i].Contents, []byte(`mode = "gateway"`), []byte(`mode = "standard"`), 1)
			}
		}
	})

	tests := []struct {
		name, path, passphrase, errorPart string
	}{
		{"wrong passphrase", baseBundle, "this is the wrong passphrase", "authentication failed"},
		{"flipped byte", flipped, testIdentityPassphrase, "authentication failed"},
		{"unknown version", unknown, testIdentityPassphrase, "unsupported"},
		{"KDF bounds", badKDF, testIdentityPassphrase, "safe bounds"},
		{"path escape", escape, testIdentityPassphrase, "'..'"},
		{"WIF mismatch", mismatch, testIdentityPassphrase, "does not match"},
		{"standard bundle with sites", mode, testIdentityPassphrase, "standard-mode"},
	}
	identityConfigRoot = target
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, err := importIdentity(identityImportOptions{Bundle: test.path, Yes: true}, []byte(test.passphrase), nil, discardIdentityOutput())
			if err == nil || !strings.Contains(err.Error(), test.errorPart) {
				t.Fatalf("error = %v, want %q", err, test.errorPart)
			}
			assertIdentityFilesEqual(t, target, want)
			backups, _ := filepath.Glob(filepath.Join(target, "*.replaced-*"))
			if len(backups) != 0 {
				t.Fatalf("rejection wrote backups: %v", backups)
			}
		})
	}
	raw, err := os.ReadFile(baseBundle)
	if err != nil {
		t.Fatal(err)
	}
	for length := 0; length < identityHeaderSize; length++ {
		truncated := filepath.Join(base, "truncated.identity")
		if err := os.WriteFile(truncated, raw[:length], 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := importIdentity(identityImportOptions{Bundle: truncated, Yes: true}, []byte(testIdentityPassphrase), nil, discardIdentityOutput()); err == nil || !strings.Contains(err.Error(), "truncated identity bundle header") {
			t.Fatalf("header truncation %d: %v", length, err)
		}
		assertIdentityFilesEqual(t, target, want)
	}
}

func TestIdentityConfirmationControlsWrites(t *testing.T) {
	installIdentityTestSeams(t)
	base := t.TempDir()
	bundle := filepath.Join(base, "node.identity")
	exportIdentityTestBundle(t, filepath.Join(base, "source"), bundle, "a")
	target := filepath.Join(base, "target")
	targetWIF, _ := testIdentityKey(t)
	wantOld := writeIdentityLayout(t, target, "a", "gateway", targetWIF, true)
	identityConfigRoot = target
	if _, err := importIdentity(identityImportOptions{Bundle: bundle}, []byte(testIdentityPassphrase), strings.NewReader("no\n"), discardIdentityOutput()); err == nil || !strings.Contains(err.Error(), "not confirmed") {
		t.Fatalf("declined confirmation: %v", err)
	}
	assertIdentityFilesEqual(t, target, wantOld)
	if _, err := importIdentity(identityImportOptions{Bundle: bundle}, []byte(testIdentityPassphrase), strings.NewReader("REPLACE\n"), discardIdentityOutput()); err != nil {
		t.Fatalf("REPLACE confirmation: %v", err)
	}
}

func TestIdentityExportRefusesOverwriteAndShortPassphrase(t *testing.T) {
	installIdentityTestSeams(t)
	root := t.TempDir()
	wif, _ := testIdentityKey(t)
	writeIdentityLayout(t, root, "a", "standard", wif, false)
	identityConfigRoot = root
	out := filepath.Join(t.TempDir(), "existing.identity")
	if err := os.WriteFile(out, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := exportIdentity(identityExportOptions{Out: out}, []byte(testIdentityPassphrase)); err == nil || !strings.Contains(err.Error(), "overwrite") {
		t.Fatalf("overwrite error = %v", err)
	}
	if _, err := exportIdentity(identityExportOptions{Out: filepath.Join(t.TempDir(), "short")}, []byte("too short")); err == nil || !strings.Contains(err.Error(), "at least 12") {
		t.Fatalf("short passphrase error = %v", err)
	}
}

func mutateIdentityRaw(t *testing.T, path string, mutate func([]byte)) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	mutate(raw)
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
}
