package main

import (
	"encoding/binary"
	"strings"
	"testing"

	"golang.org/x/crypto/argon2"
)

func TestIdentityHeaderIsAuthenticated(t *testing.T) {
	wif, pub := testIdentityKey(t)
	payload := validIdentityTestPayload(wif, pub, "gateway")
	raw, err := sealIdentityPayload(payload, []byte(testIdentityPassphrase))
	if err != nil {
		t.Fatal(err)
	}
	defer wipeBytes(raw)
	h, err := parseIdentityHeader(raw)
	if err != nil {
		t.Fatal(err)
	}
	key := argon2.IDKey([]byte(testIdentityPassphrase), h.Salt[:], h.Time, h.MemoryKiB, h.Threads, uint32(h.KeySize))
	defer wipeBytes(key)
	changed := append([]byte(nil), raw[:identityHeaderSize]...)
	binary.BigEndian.PutUint32(changed[10:14], h.Time+1) // sane, but not the authenticated header
	if _, err := openIdentityCiphertext(key, h.Nonce[:], changed, raw[identityHeaderSize:]); err == nil {
		t.Fatal("ciphertext opened after authenticated header changed")
	}
}

func TestIdentityHeaderRejections(t *testing.T) {
	wif, pub := testIdentityKey(t)
	raw, err := sealIdentityPayload(validIdentityTestPayload(wif, pub, "gateway"), []byte(testIdentityPassphrase))
	if err != nil {
		t.Fatal(err)
	}
	defer wipeBytes(raw)
	for length := 0; length < identityHeaderSize; length++ {
		if _, err := openIdentityPayload(raw[:length], []byte(testIdentityPassphrase)); err == nil || !strings.Contains(err.Error(), "truncated identity bundle header") {
			t.Fatalf("header length %d: got %v", length, err)
		}
	}
	unknown := append([]byte(nil), raw...)
	binary.BigEndian.PutUint16(unknown[8:10], 99)
	if _, err := openIdentityPayload(unknown, []byte(testIdentityPassphrase)); err == nil || !strings.Contains(err.Error(), "unsupported") {
		t.Fatalf("unknown version: %v", err)
	}
	badKDF := append([]byte(nil), raw...)
	binary.BigEndian.PutUint32(badKDF[14:18], 1024*1024)
	if _, err := openIdentityPayload(badKDF, []byte(testIdentityPassphrase)); err == nil || !strings.Contains(err.Error(), "safe bounds") {
		t.Fatalf("unbounded KDF: %v", err)
	}
}

func TestIdentityPayloadRejectsEscapeAndWIFMismatch(t *testing.T) {
	wif, pub := testIdentityKey(t)
	if err := validateIdentityPath("/etc/anvil/../shadow"); err == nil {
		t.Fatal("direct path validation accepted '..'")
	}
	payload := validIdentityTestPayload(wif, pub, "gateway")
	payload.Files[0].Path = "/etc/anvil/../shadow"
	if err := validateIdentityPayload(payload); err == nil || !strings.Contains(err.Error(), "'..'") {
		t.Fatalf("path escape: %v", err)
	}
	payload = validIdentityTestPayload(wif, pub, "gateway")
	payload.IdentityPub = strings.Repeat("0", len(pub))
	if err := validateIdentityPayload(payload); err == nil || !strings.Contains(err.Error(), "does not match") {
		t.Fatalf("WIF/public mismatch: %v", err)
	}
	payload = validIdentityTestPayload(wif, pub, "gateway")
	payload.Version++
	if err := validateIdentityPayload(payload); err == nil || !strings.Contains(err.Error(), "unsupported") {
		t.Fatalf("unknown payload version: %v", err)
	}
}

func validIdentityTestPayload(wif, pub, mode string) *identityPayload {
	node := "a"
	return &identityPayload{
		Version: identityPayloadVersion, Node: node, Mode: mode,
		IdentityPub: pub, IdentityWIF: []byte(wif),
		Files: []identityBundleFile{
			{Path: canonicalIdentityEnvPath(node), Mode: 0o600, Contents: []byte("ANVIL_IDENTITY_WIF=" + wif + "\n")},
			{Path: canonicalIdentityConfigPath(node), Mode: 0o644, Contents: []byte("[node]\nmode = \"" + mode + "\"\n")},
		},
	}
}
