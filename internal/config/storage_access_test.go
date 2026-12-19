package config

import (
	"reflect"
	"strings"
	"testing"
)

func TestStorageAccessValidationAndNormalization(t *testing.T) {
	first := "03" + strings.Repeat("ab", 32)
	second := "02" + strings.Repeat("cd", 32)
	cfg, err := Parse([]byte("[storage]\nallow = \" LISTED \"\nallowed_identities = [\" " +
		strings.ToUpper(first) + " \", \"" + second + "\", \"" + first + "\"]\n"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Storage.Allow != AllowListed || !reflect.DeepEqual(cfg.Storage.AllowedIdentities, []string{first, second}) {
		t.Fatalf("storage access = %q %v", cfg.Storage.Allow, cfg.Storage.AllowedIdentities)
	}
	for _, tc := range []struct{ input, key string }{
		{`allow = "everyone"`, "allow"},
		{`allowed_identities = ["zz"]`, "allowed_identities"},
		{`allowed_identities = ["` + first[:64] + `"]`, "allowed_identities"},
		{`allowed_identities = ["04` + first[2:] + `"]`, "allowed_identities"},
		{`allow = "operator"` + "\n" + `allowed_identities = ["bad"]`, "allowed_identities"},
	} {
		if _, err := Parse([]byte("[storage]\n" + tc.input + "\n")); err == nil || !strings.Contains(err.Error(), "storage."+tc.key) {
			t.Errorf("%s: error = %v, want storage.%s", tc.input, err, tc.key)
		}
	}
}
