package config

import (
	"strings"
	"testing"
)

func TestOperatorKeysNormalizeAndDeduplicate(t *testing.T) {
	one := "02" + strings.Repeat("11", 32)
	two := "03" + strings.Repeat("AB", 32)
	cfg, err := Parse([]byte("[api]\noperator_keys = [\" " + one + " \", \"" + one + "\", \"" + two + "\"]\n"))
	if err != nil {
		t.Fatal(err)
	}
	wantTwo := strings.ToLower(two)
	if len(cfg.API.OperatorKeys) != 2 || cfg.API.OperatorKeys[0] != one || cfg.API.OperatorKeys[1] != wantTwo {
		t.Fatalf("operator keys = %v, want [%s %s]", cfg.API.OperatorKeys, one, wantTwo)
	}
}

func TestOperatorKeysDefaultEmptyAndInvalidRefused(t *testing.T) {
	cfg, err := Parse(nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.API.OperatorKeys) != 0 {
		t.Fatalf("default operator keys = %v, want empty", cfg.API.OperatorKeys)
	}
	if _, err := Parse([]byte("[api]\noperator_keys = [\"04bad\"]\n")); err == nil || !strings.Contains(err.Error(), "api.operator_keys") {
		t.Fatalf("invalid operator key error = %v", err)
	}
}
