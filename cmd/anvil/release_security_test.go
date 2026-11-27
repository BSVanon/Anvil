package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func makeReleaseSignInputs(t *testing.T) (string, string) {
	t.Helper()
	dir := t.TempDir()
	keyPath := filepath.Join(dir, "offline.wif")
	checksumsPath := filepath.Join(dir, "checksums.txt")
	if err := runReleaseCommand([]string{"keygen", "--out", keyPath}, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(checksumsPath, []byte("00  anvil-linux-amd64\n"), 0644); err != nil {
		t.Fatal(err)
	}
	return keyPath, checksumsPath
}

func TestReleaseSignRejectsTagWithoutVAndShowsCanonicalForm(t *testing.T) {
	keyPath, checksumsPath := makeReleaseSignInputs(t)
	err := runReleaseCommand([]string{"sign", "--key", keyPath, "--tag", "3.7.0", checksumsPath}, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "v3.7.0") {
		t.Fatalf("sign error = %v, want canonical v3.7.0 guidance", err)
	}
	if _, statErr := os.Stat(checksumsPath + ".sig"); !os.IsNotExist(statErr) {
		t.Fatalf("invalid tag created signature output: %v", statErr)
	}
}

func TestReleaseVerifyRejectsInvalidTagBeforeReadingFiles(t *testing.T) {
	err := runReleaseCommand([]string{"verify", "--tag", "v3.7.0\n", "missing-checksums", "missing-signature"}, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "invalid release tag") || strings.Contains(err.Error(), "read checksums") {
		t.Fatalf("verify error = %v, want tag rejection before file reads", err)
	}
}

func TestReleaseSignRefusesInputOutputAliases(t *testing.T) {
	tests := []struct {
		name  string
		force bool
		link  func(t *testing.T, keyPath, checksumsPath string) string
	}{
		{name: "key without force", link: func(_ *testing.T, keyPath, _ string) string { return keyPath }},
		{name: "key with force", force: true, link: func(_ *testing.T, keyPath, _ string) string { return keyPath }},
		{name: "checksums with force", force: true, link: func(_ *testing.T, _, checksumsPath string) string { return checksumsPath }},
		{name: "symlink with force", force: true, link: func(t *testing.T, keyPath, _ string) string {
			path := filepath.Join(filepath.Dir(keyPath), "key-link")
			if err := os.Symlink(keyPath, path); err != nil {
				t.Fatal(err)
			}
			return path
		}},
		{name: "hard link with force", force: true, link: func(t *testing.T, _, checksumsPath string) string {
			path := filepath.Join(filepath.Dir(checksumsPath), "checksums-link")
			if err := os.Link(checksumsPath, path); err != nil {
				t.Fatal(err)
			}
			return path
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			keyPath, checksumsPath := makeReleaseSignInputs(t)
			keyBefore, err := os.ReadFile(keyPath)
			if err != nil {
				t.Fatal(err)
			}
			checksumsBefore, err := os.ReadFile(checksumsPath)
			if err != nil {
				t.Fatal(err)
			}
			args := []string{"sign", "--key", keyPath, "--tag", "v3.7.1", "--out", test.link(t, keyPath, checksumsPath)}
			if test.force {
				args = append(args, "--force")
			}
			args = append(args, checksumsPath)
			err = runReleaseCommand(args, &bytes.Buffer{})
			if err == nil || !strings.Contains(err.Error(), "must not be") {
				t.Fatalf("sign error = %v, want alias refusal", err)
			}
			keyAfter, _ := os.ReadFile(keyPath)
			checksumsAfter, _ := os.ReadFile(checksumsPath)
			if !bytes.Equal(keyAfter, keyBefore) || !bytes.Equal(checksumsAfter, checksumsBefore) {
				t.Fatal("an aliased input file was changed")
			}
		})
	}
}

func TestReleaseKeyArgumentRejectsWIFShapeWithoutEcho(t *testing.T) {
	keyArgument := "L" + strings.Repeat("1", 51)
	checksumsPath := filepath.Join(t.TempDir(), "missing-checksums.txt")
	err := runReleaseCommand([]string{"sign", "--key", keyArgument, "--tag", "v3.7.1", checksumsPath}, &bytes.Buffer{})
	if err == nil || err.Error() != "--key takes the path of a key file, not the key itself" {
		t.Fatalf("WIF-shaped argument error = %v", err)
	}
	if strings.Contains(err.Error(), keyArgument) {
		t.Fatal("WIF-shaped argument was echoed")
	}
}

func TestReleaseKeyReadErrorOmitsOperatorPath(t *testing.T) {
	path := filepath.Join(t.TempDir(), "operator-private-path")
	_, err := readReleasePrivateKey(path)
	if err == nil || strings.Contains(err.Error(), path) || !strings.Contains(err.Error(), "no such file") {
		t.Fatalf("private key read error = %v", err)
	}
}
