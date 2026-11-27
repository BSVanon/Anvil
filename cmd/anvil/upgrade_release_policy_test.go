package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	anvilrelease "github.com/BSVanon/Anvil/internal/release"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
)

func TestResolveReleaseCanonicalizesOnlyExplicitVersion(t *testing.T) {
	target, err := resolveReleaseAt("3.7.1", "anvil-linux-amd64", "unused", "https://example.test/download", http.DefaultClient)
	if err != nil || target.tag != "v3.7.1" {
		t.Fatalf("explicit version resolved to tag %q, err=%v", target.tag, err)
	}

	for _, version := range []string{
		"v03.7.1",
		"v3.7.1-rc1",
		"v3.7.1\n",
		"v1234567890.7.1",
	} {
		if _, err := resolveReleaseAt(version, "anvil-linux-amd64", "unused", "https://example.test/download", http.DefaultClient); err == nil {
			t.Errorf("resolveReleaseAt(%q) unexpectedly succeeded", version)
		}
	}
}

func TestResolveReleaseRejectsAndQuotesInvalidAPITag(t *testing.T) {
	tests := []struct {
		name string
		tag  string
	}{
		{name: "missing v is not repaired", tag: "3.7.1"},
		{name: "newline is escaped", tag: "v3.7.1\nforged"},
		{name: "long input is truncated", tag: "v" + strings.Repeat("9", 80)},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			payload, err := json.Marshal(map[string]string{"tag_name": test.tag})
			if err != nil {
				t.Fatal(err)
			}
			client := staticUpgradeClient(http.StatusOK, payload, int64(len(payload)))
			_, err = resolveReleaseAt("latest", "anvil-linux-amd64", "https://api.test/latest", "https://download.test", client)
			if err == nil || !strings.Contains(err.Error(), "invalid GitHub release tag \"") {
				t.Fatalf("API tag error = %v", err)
			}
			if strings.Contains(test.tag, "\n") && strings.Contains(err.Error(), test.tag) {
				t.Fatalf("API tag was printed with a raw control character: %q", err)
			}
			if len(test.tag) > 64 && strings.Contains(err.Error(), test.tag) {
				t.Fatalf("overlong API tag was printed in full: %q", err)
			}
		})
	}
}

func TestResolveReleaseRejectsOversizedAPIJSON(t *testing.T) {
	for _, knownLength := range []bool{true, false} {
		_, err := resolveReleaseAt(
			"latest",
			"anvil-linux-amd64",
			"https://api.test/latest",
			"https://download.test",
			sizedUpgradeClient(githubAPIMaxBytes+1, knownLength),
		)
		if err == nil || !strings.Contains(err.Error(), "too large") {
			t.Fatalf("knownLength=%v error=%v, want API size rejection", knownLength, err)
		}
	}
}

func TestUpgradeAllowUnsignedRejectsInvalidSignature(t *testing.T) {
	fixture, key := signedUpgradeFixture(t, "v3.6.2")
	fixture.tag = "v3.6.2"
	sig, err := anvilrelease.ParseSigFile(fixture.sigFile)
	if err != nil {
		t.Fatal(err)
	}
	sig[38] ^= 1
	fixture.sigFile = anvilrelease.FormatSigFile(sig)
	target, deps, _ := memoryReleaseFixture(fixture, key)
	installed := false
	_, err = verifyReleaseThen(target, t.TempDir(), true, deps, func(verifiedRelease) error {
		installed = true
		return nil
	})
	if err == nil || installed || !strings.Contains(err.Error(), "signature") {
		t.Fatalf("err=%v installed=%v, want signature failure", err, installed)
	}
}

func TestUpgradeAllowUnsignedRejectsUnknownSigner(t *testing.T) {
	fixture, _ := signedUpgradeFixture(t, "v3.6.2")
	fixture.tag = "v3.6.2"
	otherKey, _ := ec.PrivateKeyFromBytes([]byte{2})
	target, deps, _ := memoryReleaseFixture(fixture, otherKey)
	installed := false
	_, err := verifyReleaseThen(target, t.TempDir(), true, deps, func(verifiedRelease) error {
		installed = true
		return nil
	})
	if err == nil || installed || !strings.Contains(err.Error(), "unknown release signer") {
		t.Fatalf("err=%v installed=%v, want unknown signer failure", err, installed)
	}
}

func TestUpgradeAllowUnsignedRejectsNoTrustedKeys(t *testing.T) {
	fixture, key := signedUpgradeFixture(t, "v3.6.2")
	fixture.tag = "v3.6.2"
	target, deps, _ := memoryReleaseFixture(fixture, key)
	deps.verify = func(tag string, checksums, sig []byte) (*ec.PublicKey, error) {
		return anvilrelease.VerifyWithKeys(tag, checksums, sig, nil)
	}
	installed := false
	_, err := verifyReleaseThen(target, t.TempDir(), true, deps, func(verifiedRelease) error {
		installed = true
		return nil
	})
	if err == nil || installed || !strings.Contains(err.Error(), "no trusted release keys") {
		t.Fatalf("err=%v installed=%v, want no-trusted-keys failure", err, installed)
	}
}

func TestUpgradeAllowUnsignedRejectsMissingSignatureAtCutoverAndNewer(t *testing.T) {
	for _, tag := range []string{"v3.7.0", "v3.7.1"} {
		t.Run(tag, func(t *testing.T) {
			fixture, key := signedUpgradeFixture(t, tag)
			fixture.tag = tag
			fixture.missingSig = true
			target, deps, _ := memoryReleaseFixture(fixture, key)
			installed := false
			_, err := verifyReleaseThen(target, t.TempDir(), true, deps, func(verifiedRelease) error {
				installed = true
				return nil
			})
			if err == nil || installed {
				t.Fatalf("err=%v installed=%v, want missing signature failure", err, installed)
			}
		})
	}
}

func TestUpgradeAllowUnsignedRequires404(t *testing.T) {
	fixture, key := signedUpgradeFixture(t, "v3.6.2")
	fixture.tag = "v3.6.2"
	fixture.signatureStatus = http.StatusInternalServerError
	target, deps, _ := memoryReleaseFixture(fixture, key)
	installed := false
	_, err := verifyReleaseThen(target, t.TempDir(), true, deps, func(verifiedRelease) error {
		installed = true
		return nil
	})
	if err == nil || installed || !strings.Contains(err.Error(), "500") {
		t.Fatalf("err=%v installed=%v, want HTTP 500 failure", err, installed)
	}
}

func staticUpgradeClient(status int, body []byte, contentLength int64) *http.Client {
	return &http.Client{Transport: upgradeRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode:    status,
			Body:          io.NopCloser(bytes.NewReader(body)),
			Header:        make(http.Header),
			ContentLength: contentLength,
			Request:       req,
		}, nil
	})}
}
