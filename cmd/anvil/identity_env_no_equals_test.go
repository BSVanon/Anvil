package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestIdentityExportAndImportRejectEnvLineWithoutEquals(t *testing.T) {
	installIdentityTestSeams(t)
	base := t.TempDir()

	t.Run("export", func(t *testing.T) {
		source := filepath.Join(base, "export-source")
		wif, _ := testIdentityKey(t)
		writeIdentityLayout(t, source, "a", "standard", wif, false)
		envPath := filepath.Join(source, "node-a.env")
		data := []byte("ANVIL_IDENTITY_WIF=" + wif + "\nBROKEN export-secret\n")
		if err := os.WriteFile(envPath, data, 0600); err != nil {
			t.Fatal(err)
		}
		identityConfigRoot = source
		_, err := exportIdentity(identityExportOptions{Out: filepath.Join(base, "bad-export.identity"), Node: "a"}, []byte(testIdentityPassphrase))
		if err == nil || !strings.Contains(err.Error(), "unsupported syntax") || strings.Contains(err.Error(), "export-secret") {
			t.Fatalf("value-free export error=%v", err)
		}
	})

	t.Run("import", func(t *testing.T) {
		bundle := filepath.Join(base, "bad-import.identity")
		exportIdentityTestBundle(t, filepath.Join(base, "import-source"), bundle, "a")
		rewriteIdentityBundle(t, bundle, func(payload *identityPayload) {
			for i := range payload.Files {
				if payload.Files[i].Path == canonicalIdentityEnvPath("a") {
					payload.Files[i].Contents = append(payload.Files[i].Contents, []byte("BROKEN import-secret\n")...)
				}
			}
		})
		identityConfigRoot = filepath.Join(base, "import-target")
		_, err := importIdentity(identityImportOptions{Bundle: bundle, Yes: true}, []byte(testIdentityPassphrase), nil, discardIdentityOutput())
		if err == nil || !strings.Contains(err.Error(), "unsupported syntax") || strings.Contains(err.Error(), "import-secret") {
			t.Fatalf("value-free import error=%v", err)
		}
	})
}
