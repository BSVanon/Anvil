package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	anvilrelease "github.com/BSVanon/Anvil/internal/release"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
)

type upgradeReleaseFixture struct {
	tag        string
	binary     []byte
	checksums  []byte
	sigFile    []byte
	missingSig bool
}

type upgradeRoundTripFunc func(*http.Request) (*http.Response, error)

func (fn upgradeRoundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return fn(req)
}

func signedUpgradeFixture(t *testing.T, signedTag string) (upgradeReleaseFixture, *ec.PrivateKey) {
	t.Helper()
	key, err := ec.PrivateKeyFromHex("0000000000000000000000000000000000000000000000000000000000000001")
	if err != nil {
		t.Fatal(err)
	}
	binary := []byte("#!/bin/sh\necho test anvil\n")
	hash := sha256.Sum256(binary)
	checksums := []byte(fmt.Sprintf("%x  anvil-linux-amd64\n", hash))
	sig, err := anvilrelease.Sign(signedTag, checksums, key)
	if err != nil {
		t.Fatal(err)
	}
	return upgradeReleaseFixture{
		tag:       "v3.7.1",
		binary:    binary,
		checksums: checksums,
		sigFile:   anvilrelease.FormatSigFile(sig),
	}, key
}

func serveUpgradeRelease(t *testing.T, fixture upgradeReleaseFixture) (*httptest.Server, *[]string) {
	t.Helper()
	requests := []string{}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Skipf("loopback listener unavailable: %v", err)
	}
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests = append(requests, r.URL.Path)
		switch r.URL.Path {
		case "/api/latest":
			_, _ = fmt.Fprintf(w, `{"tag_name":%q}`, fixture.tag)
		case "/download/" + fixture.tag + "/anvil-linux-amd64":
			_, _ = w.Write(fixture.binary)
		case "/download/" + fixture.tag + "/checksums.txt":
			_, _ = w.Write(fixture.checksums)
		case "/download/" + fixture.tag + "/checksums.txt.sig":
			if fixture.missingSig {
				http.NotFound(w, r)
				return
			}
			_, _ = w.Write(fixture.sigFile)
		default:
			http.NotFound(w, r)
		}
	}))
	server.Listener = listener
	server.Start()
	return server, &requests
}

func fixtureDeps(server *httptest.Server, key *ec.PrivateKey) upgradeArtifactDeps {
	return upgradeArtifactDeps{
		client: server.Client(),
		verify: func(tag string, checksums, sig []byte) (*ec.PublicKey, error) {
			return anvilrelease.VerifyWithKeys(tag, checksums, sig, []*ec.PublicKey{key.PubKey()})
		},
	}
}

func fixtureTarget(t *testing.T, server *httptest.Server) releaseTarget {
	t.Helper()
	target, err := resolveReleaseAt(
		"latest",
		"anvil-linux-amd64",
		server.URL+"/api/latest",
		server.URL+"/download",
		server.Client(),
	)
	if err != nil {
		t.Fatal(err)
	}
	return target
}

func installFixtureAt(dir string) func(verifiedRelease) error {
	return func(verified verifiedRelease) error {
		_, err := installUpgradeBinary(verified.tempPath, dir, "")
		return err
	}
}

func assertInstallDirEmpty(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if errorsIsNotExist(err) {
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("install dir was touched before verification: %v", entries)
	}
}

func errorsIsNotExist(err error) bool {
	return err != nil && os.IsNotExist(err)
}

func TestUpgradeSignedReleaseInstallsAfterBothVerifications(t *testing.T) {
	fixture, key := signedUpgradeFixture(t, "v3.7.1")
	server, requests := serveUpgradeRelease(t, fixture)
	defer server.Close()
	target := fixtureTarget(t, server)
	installDir := filepath.Join(t.TempDir(), "install")

	verified, err := verifyReleaseThen(target, t.TempDir(), false, fixtureDeps(server, key), installFixtureAt(installDir))
	if err != nil {
		t.Fatalf("upgrade gate: %v", err)
	}
	if !verified.signatureWasValid || verified.signer == nil {
		t.Fatal("signed release did not report a valid signer")
	}
	got, err := os.ReadFile(filepath.Join(installDir, "anvil"))
	if err != nil || !reflect.DeepEqual(got, fixture.binary) {
		t.Fatalf("installed binary = %q, %v", got, err)
	}
	wantRequests := []string{
		"/api/latest",
		"/download/v3.7.1/anvil-linux-amd64",
		"/download/v3.7.1/checksums.txt",
		"/download/v3.7.1/checksums.txt.sig",
	}
	if !reflect.DeepEqual(*requests, wantRequests) {
		t.Fatalf("requests = %v, want pinned tag paths %v", *requests, wantRequests)
	}
}

func TestUpgradeUnsignedReleaseWritesNothing(t *testing.T) {
	fixture, key := signedUpgradeFixture(t, "v3.7.1")
	fixture.missingSig = true
	server, _ := serveUpgradeRelease(t, fixture)
	defer server.Close()
	installDir := filepath.Join(t.TempDir(), "install")
	called := false
	_, err := verifyReleaseThen(fixtureTarget(t, server), t.TempDir(), false, fixtureDeps(server, key), func(v verifiedRelease) error {
		called = true
		return installFixtureAt(installDir)(v)
	})
	if err == nil || !strings.Contains(err.Error(), "v3.7.1") || called {
		t.Fatalf("err=%v installCalled=%v", err, called)
	}
	assertInstallDirEmpty(t, installDir)
}

func TestUpgradeBadSignatureWritesNothing(t *testing.T) {
	fixture, key := signedUpgradeFixture(t, "v3.7.1")
	sig, err := anvilrelease.ParseSigFile(fixture.sigFile)
	if err != nil {
		t.Fatal(err)
	}
	sig[38] ^= 1
	fixture.sigFile = anvilrelease.FormatSigFile(sig)
	server, _ := serveUpgradeRelease(t, fixture)
	defer server.Close()
	installDir := filepath.Join(t.TempDir(), "install")
	called := false
	_, err = verifyReleaseThen(fixtureTarget(t, server), t.TempDir(), false, fixtureDeps(server, key), func(v verifiedRelease) error {
		called = true
		return installFixtureAt(installDir)(v)
	})
	if err == nil || !strings.Contains(err.Error(), "signer ") || called {
		t.Fatalf("err=%v installCalled=%v", err, called)
	}
	assertInstallDirEmpty(t, installDir)
}

func TestUpgradeMismatchedTagWritesNothing(t *testing.T) {
	fixture, key := signedUpgradeFixture(t, "v3.7.0")
	server, _ := serveUpgradeRelease(t, fixture)
	defer server.Close()
	installDir := filepath.Join(t.TempDir(), "install")
	called := false
	_, err := verifyReleaseThen(fixtureTarget(t, server), t.TempDir(), false, fixtureDeps(server, key), func(v verifiedRelease) error {
		called = true
		return installFixtureAt(installDir)(v)
	})
	if err == nil || called {
		t.Fatalf("err=%v installCalled=%v", err, called)
	}
	assertInstallDirEmpty(t, installDir)
}

func TestUpgradeSignaturePrecedesChecksumAndInstall(t *testing.T) {
	fixture, key := signedUpgradeFixture(t, "v3.7.1")
	fixture.binary = []byte("tampered binary")
	sig, err := anvilrelease.ParseSigFile(fixture.sigFile)
	if err != nil {
		t.Fatal(err)
	}
	sig[38] ^= 1
	fixture.sigFile = anvilrelease.FormatSigFile(sig)
	server, _ := serveUpgradeRelease(t, fixture)
	defer server.Close()
	called := false
	_, err = verifyReleaseThen(fixtureTarget(t, server), t.TempDir(), false, fixtureDeps(server, key), func(verifiedRelease) error {
		called = true
		return nil
	})
	if err == nil || !strings.Contains(err.Error(), "signature") || strings.Contains(strings.ToLower(err.Error()), "sha256 mismatch") || called {
		t.Fatalf("err=%v installCalled=%v; signature must fail first", err, called)
	}
}

func TestUpgradeAllowUnsignedStillChecksChecksum(t *testing.T) {
	fixture, key := signedUpgradeFixture(t, "v3.7.1")
	fixture.missingSig = true
	server, _ := serveUpgradeRelease(t, fixture)
	defer server.Close()
	installDir := filepath.Join(t.TempDir(), "install")
	verified, err := verifyReleaseThen(fixtureTarget(t, server), t.TempDir(), true, fixtureDeps(server, key), installFixtureAt(installDir))
	if err != nil {
		t.Fatalf("allow unsigned: %v", err)
	}
	if verified.signatureWasValid || verified.unsignedReason == nil {
		t.Fatal("unsigned override was not recorded")
	}
	if _, err := os.Stat(filepath.Join(installDir, "anvil")); err != nil {
		t.Fatalf("unsigned legacy binary was not installed: %v", err)
	}

	badFixture, key := signedUpgradeFixture(t, "v3.7.1")
	badFixture.missingSig = true
	badFixture.binary = []byte("checksum mismatch")
	badServer, _ := serveUpgradeRelease(t, badFixture)
	defer badServer.Close()
	badDir := filepath.Join(t.TempDir(), "install")
	called := false
	_, err = verifyReleaseThen(fixtureTarget(t, badServer), t.TempDir(), true, fixtureDeps(badServer, key), func(verifiedRelease) error {
		called = true
		return nil
	})
	if err == nil || !strings.Contains(strings.ToLower(err.Error()), "sha256 mismatch") || called {
		t.Fatalf("err=%v installCalled=%v", err, called)
	}
	assertInstallDirEmpty(t, badDir)
}

func TestResolveExplicitReleasePinsTagWithoutLatestDownload(t *testing.T) {
	target, err := resolveReleaseAt("3.7.1", "anvil-linux-amd64", "unused", "https://example.test/releases/download", http.DefaultClient)
	if err != nil {
		t.Fatal(err)
	}
	for _, artifactURL := range []string{target.binaryURL, target.checksumsURL, target.signatureURL} {
		if !strings.Contains(artifactURL, "/download/v3.7.1/") || strings.Contains(artifactURL, "/latest/") {
			t.Fatalf("artifact URL is not pinned to resolved tag: %s", artifactURL)
		}
	}
}

func TestUpgradeGateRejectsBeforeInstallWithoutNetwork(t *testing.T) {
	fixture, key := signedUpgradeFixture(t, "v3.7.1")
	sig, err := anvilrelease.ParseSigFile(fixture.sigFile)
	if err != nil {
		t.Fatal(err)
	}
	sig[38] ^= 1
	fixture.sigFile = anvilrelease.FormatSigFile(sig)
	target, deps, _ := memoryReleaseFixture(fixture, key)
	installCalled := false
	_, err = verifyReleaseThen(target, t.TempDir(), false, deps, func(verifiedRelease) error {
		installCalled = true
		return nil
	})
	if err == nil || installCalled {
		t.Fatalf("err=%v installCalled=%v; install ran before signature verification", err, installCalled)
	}
}

func TestUpgradeDownloadsOnlyFromResolvedTagWithoutNetwork(t *testing.T) {
	fixture, key := signedUpgradeFixture(t, "v3.7.1")
	target, deps, requests := memoryReleaseFixture(fixture, key)
	if _, err := verifyReleaseThen(target, t.TempDir(), false, deps, func(verifiedRelease) error { return nil }); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"https://release.test/download/v3.7.1/anvil-linux-amd64",
		"https://release.test/download/v3.7.1/checksums.txt",
		"https://release.test/download/v3.7.1/checksums.txt.sig",
	}
	if !reflect.DeepEqual(*requests, want) {
		t.Fatalf("artifact requests = %v, want %v", *requests, want)
	}
	for _, requested := range *requests {
		if strings.Contains(requested, "/latest/") {
			t.Fatalf("moving latest URL used: %s", requested)
		}
	}
}

func memoryReleaseFixture(fixture upgradeReleaseFixture, key *ec.PrivateKey) (releaseTarget, upgradeArtifactDeps, *[]string) {
	base := "https://release.test/download/" + fixture.tag + "/"
	target := releaseTarget{
		tag:          fixture.tag,
		binaryName:   "anvil-linux-amd64",
		binaryURL:    base + "anvil-linux-amd64",
		checksumsURL: base + "checksums.txt",
		signatureURL: base + "checksums.txt.sig",
	}
	requests := []string{}
	client := &http.Client{Transport: upgradeRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		requests = append(requests, req.URL.String())
		status := http.StatusOK
		var body []byte
		switch req.URL.String() {
		case target.binaryURL:
			body = fixture.binary
		case target.checksumsURL:
			body = fixture.checksums
		case target.signatureURL:
			body = fixture.sigFile
			if fixture.missingSig {
				status = http.StatusNotFound
			}
		default:
			status = http.StatusNotFound
		}
		return &http.Response{
			StatusCode: status,
			Body:       io.NopCloser(bytes.NewReader(body)),
			Header:     make(http.Header),
			Request:    req,
		}, nil
	})}
	deps := upgradeArtifactDeps{
		client: client,
		verify: func(tag string, checksums, sig []byte) (*ec.PublicKey, error) {
			return anvilrelease.VerifyWithKeys(tag, checksums, sig, []*ec.PublicKey{key.PubKey()})
		},
	}
	return target, deps, &requests
}

func TestUpgradeFixtureSignatureHexIsLowercase(t *testing.T) {
	fixture, _ := signedUpgradeFixture(t, "v3.7.1")
	line := strings.TrimSpace(string(fixture.sigFile))
	if _, err := hex.DecodeString(line); err != nil || line != strings.ToLower(line) {
		t.Fatalf("signature file is not lowercase hex: %q, %v", line, err)
	}
}
