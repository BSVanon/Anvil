package main

import (
	"bytes"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestIdentityCLIStdinPromptYesAndNoLeaks(t *testing.T) {
	installIdentityTestSeams(t)
	base := t.TempDir()
	source, target := filepath.Join(base, "source"), filepath.Join(base, "target")
	bundle := filepath.Join(base, "cli.identity")
	sourceWIF, _ := testIdentityKey(t)
	writeIdentityLayout(t, source, "a", "gateway", sourceWIF, true)
	identityConfigRoot = source
	var stdout, stderr, logs bytes.Buffer
	oldLog := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(oldLog) })
	if err := runIdentityCommand(
		[]string{"export", "--out", bundle, "--node", "a", "--passphrase-stdin"},
		strings.NewReader(testIdentityPassphrase+"\n"), &stdout, &stderr,
	); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stdout.String(), "private key") || !strings.Contains(stdout.String(), "Wallet records are not included") {
		t.Fatalf("export warnings missing: %s", stdout.String())
	}
	targetWIF, _ := testIdentityKey(t)
	writeIdentityLayout(t, target, "a", "gateway", targetWIF, true)
	identityConfigRoot = target
	if err := runIdentityCommand(
		[]string{"import", bundle, "--passphrase-stdin"},
		strings.NewReader(testIdentityPassphrase+"\nREPLACE\n"), &stdout, &stderr,
	); err != nil {
		t.Fatal(err)
	}
	combined := stdout.String() + stderr.String() + logs.String()
	for _, secret := range []string{sourceWIF, targetWIF, testIdentityPassphrase} {
		if strings.Contains(combined, secret) {
			t.Fatal("stdout, stderr, or logs leaked a secret")
		}
	}

	// --yes must not consume or require a confirmation line.
	target2 := filepath.Join(base, "target-yes")
	yesWIF, _ := testIdentityKey(t)
	writeIdentityLayout(t, target2, "a", "gateway", yesWIF, true)
	identityConfigRoot = target2
	if err := runIdentityCommand(
		[]string{"import", bundle, "--passphrase-stdin", "--yes"},
		strings.NewReader(testIdentityPassphrase+"\n"), io.Discard, io.Discard,
	); err != nil {
		t.Fatalf("--yes import: %v", err)
	}
}

func TestIdentityCLIRejectsShortStdinPassphrase(t *testing.T) {
	installIdentityTestSeams(t)
	root := t.TempDir()
	wif, _ := testIdentityKey(t)
	writeIdentityLayout(t, root, "a", "standard", wif, false)
	identityConfigRoot = root
	err := runIdentityCommand(
		[]string{"export", "--out", filepath.Join(t.TempDir(), "short.identity"), "--passphrase-stdin"},
		strings.NewReader("short\n"), io.Discard, io.Discard,
	)
	if err == nil || !strings.Contains(err.Error(), "at least 12") {
		t.Fatalf("short stdin passphrase: %v", err)
	}
	if identityPassphraseLongEnough([]byte(strings.Repeat("é", 11))) {
		t.Fatal("11 multi-byte characters passed the 12-character minimum")
	}
}

func TestVerifyRunningIdentityUsesLoopbackStatus(t *testing.T) {
	oldClient := identityClient
	defer func() { identityClient = oldClient }()
	var requested string
	identityClient = &http.Client{Transport: roundTripIdentityFunc(func(req *http.Request) (*http.Response, error) {
		requested = req.URL.String()
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(`{"identity_key":"expected"}`)),
			Header:     make(http.Header),
		}, nil
	})}
	config := []byte("[node]\napi_listen = \"0.0.0.0:9444\"\n")
	if err := verifyRunningIdentity(config, "expected"); err != nil {
		t.Fatal(err)
	}
	if requested != "http://127.0.0.1:9444/status" {
		t.Fatalf("requested %q", requested)
	}
}

type roundTripIdentityFunc func(*http.Request) (*http.Response, error)

func (f roundTripIdentityFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestIdentityImportFailureDoesNotNameSecrets(t *testing.T) {
	installIdentityTestSeams(t)
	path := filepath.Join(t.TempDir(), "bad.identity")
	if err := os.WriteFile(path, []byte("not a bundle"), 0o600); err != nil {
		t.Fatal(err)
	}
	secret := "never-print-this-passphrase"
	_, err := importIdentity(identityImportOptions{Bundle: path, Yes: true}, []byte(secret), nil, io.Discard)
	if err == nil || strings.Contains(err.Error(), secret) {
		t.Fatalf("error leaked passphrase: %v", err)
	}
}
