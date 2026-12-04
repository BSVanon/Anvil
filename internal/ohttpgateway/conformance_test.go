package ohttpgateway

import (
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	ohttp "github.com/chris-wood/ohttp-go"
	"github.com/cloudflare/circl/hpke"
)

func encapsulateWithWireSuite(t *testing.T, config ohttp.PublicConfig, wireKEM hpke.KEM, kdf hpke.KDF, aead hpke.AEAD) []byte {
	t.Helper()
	actualKEM := hpke.KEM_X25519_HKDF_SHA256
	suite := hpke.NewSuite(actualKEM, kdf, aead)
	publicKey, err := actualKEM.Scheme().UnmarshalBinaryPublicKey(config.PublicKeyBytes)
	if err != nil {
		t.Fatal(err)
	}
	info := append([]byte("message/bhttp request"), 0, config.ID)
	for _, id := range []uint16{uint16(wireKEM), uint16(kdf), uint16(aead)} {
		var encoded [2]byte
		binary.BigEndian.PutUint16(encoded[:], id)
		info = append(info, encoded[:]...)
	}
	sender, err := suite.NewSender(publicKey, info)
	if err != nil {
		t.Fatal(err)
	}
	enc, sealer, err := sender.Setup(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ciphertext, err := sealer.Seal([]byte("request"), nil)
	if err != nil {
		t.Fatal(err)
	}
	raw := make([]byte, 7, 7+len(enc)+len(ciphertext))
	raw[0] = config.ID
	binary.BigEndian.PutUint16(raw[1:3], uint16(wireKEM))
	binary.BigEndian.PutUint16(raw[3:5], uint16(kdf))
	binary.BigEndian.PutUint16(raw[5:7], uint16(aead))
	raw = append(raw, enc...)
	return append(raw, ciphertext...)
}

func TestDecapsulateRejectsEveryUnadvertisedSuiteID(t *testing.T) {
	gateway, err := Open(t.TempDir(), Options{Grace: time.Hour, PerMinute: 10, Random: deterministicRandom(1)})
	if err != nil {
		t.Fatal(err)
	}
	config := firstConfig(t, gateway.Configs())
	tests := []struct {
		name string
		kem  hpke.KEM
		kdf  hpke.KDF
		aead hpke.AEAD
	}{
		{"KEM", hpke.KEM_P256_HKDF_SHA256, hpke.KDF_HKDF_SHA256, hpke.AEAD_AES128GCM},
		{"KDF", hpke.KEM_X25519_HKDF_SHA256, hpke.KDF_HKDF_SHA384, hpke.AEAD_AES128GCM},
		{"AEAD", hpke.KEM_X25519_HKDF_SHA256, hpke.KDF_HKDF_SHA256, hpke.AEAD_AES256GCM},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			raw := encapsulateWithWireSuite(t, config, test.kem, test.kdf, test.aead)
			if _, _, err := gateway.Decapsulate(raw); !errors.Is(err, ErrDecrypt) {
				t.Fatalf("mismatched %s error = %v, want ErrDecrypt", test.name, err)
			}
		})
	}
}

func TestExpiredPreviousKeyIsRemovedByDecapsulateAndOpen(t *testing.T) {
	for _, trigger := range []string{"decapsulate", "open"} {
		t.Run(trigger, func(t *testing.T) {
			dir := t.TempDir()
			now := time.Unix(1_800_000_000, 0)
			gateway, err := Open(dir, Options{Grace: time.Minute, PerMinute: 10, Now: func() time.Time { return now }, Random: deterministicRandom(1, 2)})
			if err != nil {
				t.Fatal(err)
			}
			oldClient := ohttp.NewDefaultClient(firstConfig(t, gateway.Configs()))
			oldRequest, _, err := oldClient.EncapsulateRequest([]byte("old key"))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := gateway.Rotate(); err != nil {
				t.Fatal(err)
			}
			now = now.Add(time.Minute)
			if trigger == "open" {
				gateway, err = Open(dir, Options{Grace: time.Minute, PerMinute: 10, Now: func() time.Time { return now }, Random: deterministicRandom(3)})
				if err != nil {
					t.Fatal(err)
				}
			} else if _, _, err := gateway.Decapsulate(oldRequest.Marshal()); !errors.Is(err, ErrUnknownKey) {
				t.Fatalf("expired previous request = %v, want ErrUnknownKey", err)
			}
			if gateway.Status().PreviousID != nil {
				t.Fatalf("expired previous key remains in memory: %+v", gateway.Status())
			}
			raw, err := os.ReadFile(filepath.Join(dir, keyFileName))
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(raw), "previous") {
				t.Fatalf("expired previous key remains on disk: %s", raw)
			}
		})
	}
}

func TestRotationKeepsCommittedKeyAfterDirectorySyncWarning(t *testing.T) {
	var warnings []string
	dir := t.TempDir()
	gateway, err := Open(dir, Options{
		Grace: time.Hour, PerMinute: 10, Random: deterministicRandom(1, 2),
		Warn: func(message string) { warnings = append(warnings, message) },
	})
	if err != nil {
		t.Fatal(err)
	}
	previousSync := syncDirectory
	syncDirectory = func(*os.File) error { return errors.New("test directory sync failure") }
	t.Cleanup(func() { syncDirectory = previousSync })

	status, err := gateway.Rotate()
	if err != nil {
		t.Fatalf("rotation after committed rename = %v", err)
	}
	if status.CurrentID != 2 || firstConfig(t, gateway.Configs()).ID != 2 {
		t.Fatalf("in-memory key rolled back after committed rename: %+v", status)
	}
	var stored storedKeys
	raw, err := os.ReadFile(filepath.Join(dir, keyFileName))
	if err != nil || json.Unmarshal(raw, &stored) != nil || stored.Current.ID != 2 {
		t.Fatalf("persisted key after warning = %s, error %v", raw, err)
	}
	if len(warnings) != 1 || warnings[0] != "OHTTP key file was replaced; a final permission or directory sync check failed" {
		t.Fatalf("rotation warnings = %q", warnings)
	}
}
