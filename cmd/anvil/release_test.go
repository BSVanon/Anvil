package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReleaseKeygenSignVerifyRoundTrip(t *testing.T) {
	dir := t.TempDir()
	keyPath := filepath.Join(dir, "offline.wif")
	checksumsPath := filepath.Join(dir, "checksums.txt")
	checksums := []byte("0123456789abcdef  anvil-linux-amd64\n")
	if err := os.WriteFile(checksumsPath, checksums, 0644); err != nil {
		t.Fatal(err)
	}

	var keygenOut bytes.Buffer
	if err := runReleaseCommand([]string{"keygen", "--out", keyPath}, &keygenOut); err != nil {
		t.Fatalf("keygen: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(keygenOut.String()), "\n")
	if len(lines) != 2 || len(lines[0]) != 66 {
		t.Fatalf("unexpected keygen output %q", keygenOut.String())
	}
	info, err := os.Stat(keyPath)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0600 {
		t.Fatalf("key mode = %o, want 0600", got)
	}

	var signOut bytes.Buffer
	if err := runReleaseCommand([]string{
		"sign", "--key", keyPath, "--tag", "v3.7.1", checksumsPath,
	}, &signOut); err != nil {
		t.Fatalf("sign: %v", err)
	}
	if got := strings.TrimSpace(signOut.String()); got != lines[0] {
		t.Fatalf("signer = %q, want %q", got, lines[0])
	}

	var verifyOut bytes.Buffer
	if err := runReleaseCommand([]string{
		"verify", "--tag", "v3.7.1", checksumsPath, checksumsPath + ".sig", "--key", lines[0],
	}, &verifyOut); err != nil {
		t.Fatalf("verify: %v", err)
	}
	if got := strings.TrimSpace(verifyOut.String()); got != lines[0] {
		t.Fatalf("verified signer = %q, want %q", got, lines[0])
	}
}

func TestReleaseKeygenRefusesOverwrite(t *testing.T) {
	path := filepath.Join(t.TempDir(), "offline.wif")
	if err := os.WriteFile(path, []byte("keep me"), 0600); err != nil {
		t.Fatal(err)
	}
	err := runReleaseCommand([]string{"keygen", "--out", path}, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "refusing to overwrite") {
		t.Fatalf("keygen error = %v", err)
	}
	got, readErr := os.ReadFile(path)
	if readErr != nil || string(got) != "keep me" {
		t.Fatalf("existing key changed: %q, %v", got, readErr)
	}
}

func TestReleaseSignRefusesOverwriteWithoutForce(t *testing.T) {
	dir := t.TempDir()
	keyPath := filepath.Join(dir, "offline.wif")
	checksumsPath := filepath.Join(dir, "checksums.txt")
	if err := runReleaseCommand([]string{"keygen", "--out", keyPath}, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(checksumsPath, []byte("hash  binary\n"), 0644); err != nil {
		t.Fatal(err)
	}
	args := []string{"sign", "--key", keyPath, "--tag", "v3.7.1", checksumsPath}
	if err := runReleaseCommand(args, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	err := runReleaseCommand(args, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "refusing to overwrite") {
		t.Fatalf("second sign error = %v", err)
	}
}

func TestWriteSignatureFileKeepsForcedTargetOnWriteFailure(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "checksums.txt.sig")
	if err := os.WriteFile(target, []byte("existing"), 0644); err != nil {
		t.Fatal(err)
	}
	old := signatureFileWrite
	signatureFileWrite = func(*os.File, []byte) (int, error) { return 0, errors.New("injected") }
	t.Cleanup(func() { signatureFileWrite = old })
	if err := writeSignatureFile(target, []byte("replacement"), true); err == nil {
		t.Fatal("writeSignatureFile unexpectedly succeeded")
	}
	contents, err := os.ReadFile(target)
	if err != nil || string(contents) != "existing" {
		t.Fatalf("target = %q, %v", contents, err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".anvil-signature-") {
			t.Fatalf("temporary signature file remains: %s", entry.Name())
		}
	}
}

func TestWriteSignatureFileWithoutHardLinksCleansUpFailedWrite(t *testing.T) {
	oldLink, oldWrite := signatureFileLink, signatureFileWrite
	signatureFileLink = func(string, string) error {
		return &os.LinkError{Op: "link", Err: errors.New("operation not permitted")}
	}
	t.Cleanup(func() { signatureFileLink, signatureFileWrite = oldLink, oldWrite })
	dir := t.TempDir()
	target := filepath.Join(dir, "checksums.txt.sig")
	calls := 0
	signatureFileWrite = func(f *os.File, b []byte) (int, error) {
		calls++
		if calls == 2 {
			return 0, errors.New("injected")
		}
		return f.Write(b)
	}
	if err := writeSignatureFile(target, []byte("sig"), false); err == nil {
		t.Fatal("writeSignatureFile unexpectedly succeeded")
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("directory has %d entries after a failed write, want none", len(entries))
	}
}

func TestWriteSignatureFileWithoutHardLinks(t *testing.T) {
	old := signatureFileLink
	signatureFileLink = func(string, string) error {
		return &os.LinkError{Op: "link", Err: errors.New("operation not permitted")}
	}
	t.Cleanup(func() { signatureFileLink = old })
	dir := t.TempDir()
	target := filepath.Join(dir, "checksums.txt.sig")
	if err := writeSignatureFile(target, []byte("first"), false); err != nil {
		t.Fatalf("write without hard links: %v", err)
	}
	if err := writeSignatureFile(target, []byte("second"), false); err == nil || !strings.Contains(err.Error(), "refusing to overwrite") {
		t.Fatalf("second write error = %v", err)
	}
	contents, err := os.ReadFile(target)
	if err != nil || string(contents) != "first" {
		t.Fatalf("target = %q, %v", contents, err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Fatalf("directory has %d entries, want only the signature", len(entries))
	}
}
