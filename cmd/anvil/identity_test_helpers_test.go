package main

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
)

const testIdentityPassphrase = "correct horse battery staple"

func testIdentityKey(t *testing.T) (string, string) {
	t.Helper()
	key, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	wif := key.Wif()
	pub, err := identityPublicKey([]byte(wif))
	if err != nil {
		t.Fatal(err)
	}
	return wif, pub
}

func writeIdentityLayout(t *testing.T, root, node, mode, wif string, sites bool) map[string][]byte {
	t.Helper()
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	files := map[string][]byte{
		"node-" + node + ".env":  []byte(identityEnvHeader + "ANVIL_IDENTITY_WIF=" + wif + "\nANVIL_TAAL_API_KEY=test-key\n"),
		"node-" + node + ".toml": []byte(fmt.Sprintf("[node]\nname = %q\nmode = %q\napi_listen = %q\n\n# operator settings\n", "test-"+node, mode, "127.0.0.1:9333")),
	}
	if sites {
		files["gateway-sites.conf"] = []byte("# operator sites\ndomain example.test\n")
	}
	for name, contents := range files {
		mode := os.FileMode(0o644)
		if filepath.Ext(name) == ".env" {
			mode = 0o600
		} else if name == "gateway-sites.conf" {
			mode = 0o640
		}
		if err := os.WriteFile(filepath.Join(root, name), contents, mode); err != nil {
			t.Fatal(err)
		}
	}
	return files
}

func installIdentityTestSeams(t *testing.T) {
	t.Helper()
	oldRoot, oldNow := identityConfigRoot, identityNow
	oldRootCheck := identityRootCheck
	oldRestart, oldVerify := identityRestart, identityVerify
	oldWrite, oldSitesOwner, oldApplyOwner := identityWriteTarget, identitySitesOwner, identityApplyOwner
	identityRootCheck = func() error { return nil }
	identityNow = func() time.Time { return time.Date(2026, 11, 27, 12, 34, 56, 789, time.UTC) }
	identityRestart = func(string) error { return nil }
	identityVerify = func([]byte, string) error { return nil }
	identityWriteTarget = writeIdentityTarget
	identityApplyOwner = applyIdentityOwner
	ownerInfo, err := os.Stat(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	testOwner := identityOwnerFromInfo(ownerInfo)
	identitySitesOwner = func() (identityOwner, error) { return testOwner, nil }
	t.Cleanup(func() {
		identityConfigRoot, identityNow = oldRoot, oldNow
		identityRootCheck = oldRootCheck
		identityRestart, identityVerify = oldRestart, oldVerify
		identityWriteTarget, identitySitesOwner, identityApplyOwner = oldWrite, oldSitesOwner, oldApplyOwner
	})
}

func exportIdentityTestBundle(t *testing.T, source, out, node string) (string, string) {
	t.Helper()
	wif, pub := testIdentityKey(t)
	writeIdentityLayout(t, source, node, "gateway", wif, true)
	identityConfigRoot = source
	if _, err := exportIdentity(identityExportOptions{Out: out, Node: node}, []byte(testIdentityPassphrase)); err != nil {
		t.Fatal(err)
	}
	return wif, pub
}

func rewriteIdentityBundle(t *testing.T, path string, mutate func(*identityPayload)) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	payload, err := openIdentityPayload(raw, []byte(testIdentityPassphrase))
	wipeBytes(raw)
	if err != nil {
		t.Fatal(err)
	}
	mutate(payload)
	encoded, err := sealIdentityPayload(payload, []byte(testIdentityPassphrase))
	wipeIdentityPayload(payload)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, encoded, 0o600); err != nil {
		t.Fatal(err)
	}
	wipeBytes(encoded)
}

func assertIdentityFilesEqual(t *testing.T, root string, want map[string][]byte) {
	t.Helper()
	for name, contents := range want {
		got, err := os.ReadFile(filepath.Join(root, name))
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		if !bytes.Equal(got, contents) {
			t.Errorf("%s contents differ", name)
		}
	}
}

func discardIdentityOutput() io.Writer { return io.Discard }
