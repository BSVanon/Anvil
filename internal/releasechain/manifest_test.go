package releasechain

import (
	"encoding/json"
	"strings"
	"testing"
)

func validManifestFixture() Manifest {
	hash := strings.Repeat("a", 64)
	return Manifest{Format: ManifestFormat, Version: ManifestVersion, Tag: "v3.7.0", Checksums: []byte(hash + "  anvil-linux-amd64\n"), Signature: []byte("00\n"), Binaries: []ManifestBinary{{Name: "anvil-linux-amd64", Size: 10, SHA256: hash, Compression: "zstd", CompressedSize: 8, CompressedSHA256: strings.Repeat("b", 64), Parts: []string{strings.Repeat("1", 64)}}}}
}

func TestManifestDecodeStrict(t *testing.T) {
	base := validManifestFixture()
	raw, err := json.Marshal(base)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := DecodeManifest(raw); err != nil {
		t.Fatalf("valid: %v", err)
	}
	t.Run("unknown", func(t *testing.T) {
		bad := append([]byte(nil), raw[:len(raw)-1]...)
		bad = append(bad, []byte(`,"unknown":1}`)...)
		if _, err := DecodeManifest(bad); err == nil {
			t.Fatal("accepted unknown field")
		}
	})
	t.Run("trailing", func(t *testing.T) {
		if _, err := DecodeManifest(append(raw, []byte(` {}`)...)); err == nil {
			t.Fatal("accepted trailing JSON")
		}
	})
	t.Run("bad-tag", func(t *testing.T) { m := base; m.Tag = "3.7.0"; mustRejectManifest(t, m) })
	t.Run("sha-differs", func(t *testing.T) {
		m := base
		m.Binaries[0].SHA256 = strings.Repeat("c", 64)
		mustRejectManifest(t, m)
	})
	t.Run("duplicate-parts", func(t *testing.T) {
		m := base
		m.Binaries[0].Parts = append(m.Binaries[0].Parts, m.Binaries[0].Parts[0])
		mustRejectManifest(t, m)
	})
	t.Run("oversize-checksums", func(t *testing.T) {
		m := base
		m.Checksums = make([]byte, MaxChecksumsData+1)
		encoded, _ := json.Marshal(m)
		if _, err := DecodeManifest(encoded); err == nil {
			t.Fatal("accepted oversize checksums")
		}
	})
	t.Run("oversize-signature", func(t *testing.T) {
		m := base
		m.Signature = make([]byte, MaxSignatureFileData+1)
		mustRejectManifest(t, m)
	})
	t.Run("missing", func(t *testing.T) {
		var object map[string]any
		if err := json.Unmarshal(raw, &object); err != nil {
			t.Fatal(err)
		}
		delete(object, "tag")
		bad, _ := json.Marshal(object)
		if _, err := DecodeManifest(bad); err == nil {
			t.Fatal("accepted missing field")
		}
	})
}

func mustRejectManifest(t *testing.T, m Manifest) {
	t.Helper()
	raw, _ := json.Marshal(m)
	if _, err := DecodeManifest(raw); err == nil {
		t.Fatal("manifest was accepted")
	}
}
