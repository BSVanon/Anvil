package declared

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestDeclarationNamesAcrossEntryPoints(t *testing.T) {
	var template Declaration
	if err := json.Unmarshal(readFixture(t, "valid", "tm_test_template.json"), &template); err != nil {
		t.Fatal(err)
	}
	color := "color_" + strings.Repeat("a0", 32) + "_0"
	for _, tc := range []struct {
		name         string
		valid, limit bool
	}{
		{"tm_1abc", true, false},
		{"tm_" + color, true, false},
		{"ls_" + color, true, false},
		{"tm_" + strings.Repeat("a", 232), true, false},
		{"ls_" + strings.Repeat("a", 232), true, false},
		{"tm_a__b", false, false},
		{"tm_a_", false, false},
		{"tm_", false, false},
		{"TM_a", false, false},
		{"tm_a-b", false, false},
		{"tm_" + strings.Repeat("a", 233), false, true},
		{"ls_" + strings.Repeat("a", 233), false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			item := template
			isService := strings.HasPrefix(tc.name, "ls_")
			if isService {
				item.Service = tc.name
			} else {
				item.Manager = tc.name
			}
			data, err := json.Marshal(item)
			if err != nil {
				t.Fatal(err)
			}
			_, err = Parse(data)
			var refusal *Error
			if tc.valid {
				if err != nil {
					t.Errorf("valid declaration: %v", err)
				}
			} else if !errors.As(err, &refusal) || refusal.Code != CodeBadName ||
				(tc.limit && !strings.Contains(refusal.Message, "235-byte declaration file-name limit")) {
				t.Errorf("invalid name: %v", err)
			}
			_, validStem := declarationFileStem(item.Manager + ".json")
			if validStem != (isService || tc.valid) {
				t.Errorf("file stem accepted = %t", validStem)
			}
			dir := t.TempDir()
			writeFile(t, dir, item.Manager+".json", data)
			wantService := ""
			if tc.valid {
				wantService = item.Service
			}
			if got := AdvertBinding(dir, item.Manager); got != wantService {
				t.Errorf("AdvertBinding = %q, want %q", got, wantService)
			}
			if tc.limit {
				_, refused := LoadDir(dir, nil)
				if len(refused) != 1 || refused[0].Code != CodeBadName || !strings.Contains(refused[0].Message, "235-byte declaration file-name limit") {
					t.Errorf("file refusal = %+v", refused)
				}
			}
		})
	}
}

func TestDeclarationMode(t *testing.T) {
	base := bytes.TrimSpace(readFixture(t, "valid", "tm_test_template.json"))
	for _, tc := range []struct {
		value string
		valid bool
	}{
		{"", true}, {`"strict"`, true}, {`"federated"`, true},
		{`"Strict"`, false}, {`"fairly_strict"`, false}, {`""`, false}, {"null", false}, {"true", false},
	} {
		t.Run(tc.value, func(t *testing.T) {
			data := bytes.Clone(base)
			if tc.value != "" {
				data = append(data[:len(data)-1], (`,"mode":` + tc.value + "}")...)
			}
			declaration, err := Parse(data)
			if !tc.valid {
				var refusal *Error
				if !errors.As(err, &refusal) || refusal.Code != "bad_mode" || refusal.Location != "mode" {
					t.Fatalf("Parse = %v, want bad_mode at mode", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			encoded, err := json.Marshal(declaration)
			var fields map[string]json.RawMessage
			if err != nil || json.Unmarshal(encoded, &fields) != nil || string(fields["mode"]) != tc.value {
				t.Fatalf("declaration did not round-trip mode %q: %s (%v)", tc.value, encoded, err)
			}
		})
	}
}
