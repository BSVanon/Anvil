package main

import (
	"errors"
	"strings"
	"testing"
)

func TestSafeIdentityConfigErrorAttributesSensitiveConfigsWithoutValues(t *testing.T) {
	tests := []struct {
		name, data, want string
		err              error
	}{
		{
			name: "parse error on another line",
			data: "[api]\nauth_token = \"do-not-print\"\nrate_limit = \"not-an-integer\"\n",
			want: "line 3",
		},
		{
			name: "parse error on sensitive line",
			data: "[api]\nauth_token = \"do-not-print\n",
			want: "line 2 contains sensitive setting api.auth_token",
		},
		{
			name: "text typed where a key belongs is never echoed",
			data: "[api]\nauth_token = \"do-not-print\"\nKxDoNotEchoThisText =\n",
			want: "line 3",
		},
		{
			name: "validation error without position",
			data: "[api]\nauth_token = \"do-not-print\"\n",
			want: "details hidden because it holds sensitive setting api.auth_token",
			err:  errors.New("validation failed: do-not-print"),
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.err
			if err == nil {
				_, err = validateIdentityConfig([]byte(tc.data), "/etc/anvil/node-a.toml", false)
			}
			if err == nil {
				t.Fatal("invalid settings accepted")
			}
			if tc.err != nil {
				err = safeIdentityConfigError("/etc/anvil/node-a.toml", []byte(tc.data), err)
			}
			got := err.Error()
			if !strings.Contains(got, tc.want) || strings.Contains(got, "do-not-print") || strings.Contains(got, "not-an-integer") || strings.Contains(got, "DoNotEcho") {
				t.Fatalf("error = %q", got)
			}
		})
	}
}

func TestParseIdentityEnvHandlesExtraValuesWithEquals(t *testing.T) {
	values, omitted, err := parseIdentityEnv([]byte("ANVIL_IDENTITY_WIF=x\nEXTRA_SETTING=left=right\n"), true)
	values.wipe()
	if err != nil || len(omitted) != 1 || omitted[0] != "EXTRA_SETTING" {
		t.Fatalf("export parse: omitted=%v err=%v", omitted, err)
	}
	for _, allowExtras := range []bool{true, false} {
		values, _, err := parseIdentityEnv([]byte("ANVIL_IDENTITY_WIF=left=right\n"), allowExtras)
		values.wipe()
		if err == nil || strings.Contains(err.Error(), "left=right") {
			t.Fatalf("allowed variable with second equals: %v", err)
		}
	}
	values, _, err = parseIdentityEnv([]byte("ANVIL_IDENTITY_WIF=x\nEXTRA_SETTING=left=right\n"), false)
	values.wipe()
	if err == nil || !strings.Contains(err.Error(), "EXTRA_SETTING") || strings.Contains(err.Error(), "left=right") {
		t.Fatalf("import extra: %v", err)
	}
}
