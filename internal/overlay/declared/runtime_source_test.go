package declared

import "testing"

func compatibilityRuntimeDeclaration(t *testing.T, source string) []byte {
	t.Helper()
	return encodedDeclaration(t, func(declaration *Declaration) {
		declaration.Lookup.Legacy = Legacy{Metadata: "fields", Fields: []LegacyField{{
			Name: "runtime_value", Runtime: &source,
		}}}
	})
}

func TestCompatibilityRuntimeSourcesValidateAndFingerprint(t *testing.T) {
	dir := t.TempDir()
	fingerprints := make(map[string]string)
	for _, source := range []string{LegacyRuntimeOutpoint, LegacyRuntimeAdmissionTime} {
		data := compatibilityRuntimeDeclaration(t, source)
		if _, err := Parse(data); err != nil {
			t.Fatalf("runtime source %q: %v", source, err)
		}
		writeFile(t, dir, "tm_test_tagged.json", data)
		loaded, refused := LoadDir(dir, nil)
		if len(refused) != 0 || len(loaded) != 1 {
			t.Fatalf("runtime source %q loaded=%v refused=%v", source, loaded, refused)
		}
		fingerprints[source] = loaded[0].Fingerprint
	}
	if fingerprints[LegacyRuntimeOutpoint] == fingerprints[LegacyRuntimeAdmissionTime] {
		t.Fatal("runtime source did not affect declaration fingerprint")
	}
}

func TestCompatibilityUnknownRuntimeSourceIsInvalid(t *testing.T) {
	if _, err := Parse(compatibilityRuntimeDeclaration(t, "unknown")); err == nil || errorCode(err) != CodeInvalid {
		t.Fatalf("unknown runtime source error = %v, want invalid", err)
	}
}
