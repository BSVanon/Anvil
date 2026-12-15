package declared

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"testing"
)

func declarationWithAdmissionFields(t *testing.T, fields string) []byte {
	t.Helper()
	base := string(readFixture(t, "valid", "tm_test_tagged.json"))
	return []byte(strings.Replace(base, `"scan": "first_match",`, fields, 1))
}

func TestAdmissionKnobsParseAndValidate(t *testing.T) {
	for _, test := range []struct {
		name   string
		fields string
		ok     bool
		path   string
	}{
		{"minimum", `"scan":"single_match","admit_on":"network_accepted","max_tx_beef_bytes":1024,`, true, ""},
		{"maximum", `"scan":"all_outputs","admit_on":"local_mempool","max_tx_beef_bytes":67108864,`, true, ""},
		{"scan enum", `"scan":"some_outputs",`, false, "admission.scan"},
		{"admit enum", `"scan":"all_outputs","admit_on":"eventually",`, false, "admission.admit_on"},
		{"below minimum", `"scan":"all_outputs","max_tx_beef_bytes":1023,`, false, "admission.max_tx_beef_bytes"},
		{"above maximum", `"scan":"all_outputs","max_tx_beef_bytes":67108865,`, false, "admission.max_tx_beef_bytes"},
		{"scan wrong type", `"scan":7,`, false, "admission.scan"},
		{"admit wrong type", `"scan":"all_outputs","admit_on":true,`, false, "admission.admit_on"},
		{"cap wrong type", `"scan":"all_outputs","max_tx_beef_bytes":"1024",`, false, "admission.max_tx_beef_bytes"},
	} {
		t.Run(test.name, func(t *testing.T) {
			declaration, err := Parse(declarationWithAdmissionFields(t, test.fields))
			if test.ok {
				if err != nil || declaration == nil {
					t.Fatalf("Parse: %v", err)
				}
				return
			}
			var typed *Error
			if err == nil || !errors.As(err, &typed) {
				t.Fatalf("error=%v, want located refusal %q", err, test.path)
			}
			if typed.Location != test.path {
				t.Fatalf("error=%v location=%q, want %q", err, typed.Location, test.path)
			}
		})
	}
}

func TestExistingDeclarationFingerprintAndDefaultsStayUnchanged(t *testing.T) {
	dir := t.TempDir()
	name := "tm_test_tagged.json"
	data := readFixture(t, "valid", name)
	writeFile(t, dir, name, data)
	loaded, refused := LoadDir(dir, nil)
	want := sha256.Sum256(data)
	if len(refused) != 0 || len(loaded) != 1 {
		t.Fatalf("loaded=%v refused=%v", loaded, refused)
	}
	if loaded[0].Fingerprint != hex.EncodeToString(want[:]) {
		t.Fatalf("fingerprint=%s want=%x", loaded[0].Fingerprint, want)
	}
	admission := loaded[0].Decl.Admission
	if admission.AdmitOn != "" || admission.MaxTxBEEFBytes != nil || admission.Scan != "first_match" {
		t.Fatalf("legacy declaration defaults changed: %+v", admission)
	}
}
