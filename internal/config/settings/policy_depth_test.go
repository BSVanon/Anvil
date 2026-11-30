package settings_test

import (
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/config/settings"
)

type rootOnlyNodeShape struct {
	DataDir string `toml:"data_dir"`
}

type nestedRootOnlySchema struct {
	Node rootOnlyNodeShape `toml:"node"`
}

type sliceRootOnlySchema struct {
	Node []rootOnlyNodeShape `toml:"node"`
}

func TestRootOnlyPolicyDescendsThroughEveryTOMLShape(t *testing.T) {
	tests := []struct {
		name    string
		schema  any
		overlay string
	}{
		{"nested struct", nestedRootOnlySchema{}, "[node]\ndata_dir = '/x'\n"},
		{"parent inline table", nestedRootOnlySchema{}, "node = {data_dir='/x'}\n"},
		{"slice inline tables", sliceRootOnlySchema{}, "node = [{data_dir='/x'}]\n"},
		{"array of tables", sliceRootOnlySchema{}, "[[node]]\ndata_dir = '/x'\n"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, err := settings.MergeText(nil, []byte(test.overlay), test.schema)
			if err == nil || !strings.Contains(err.Error(), "root-only") {
				t.Fatalf("MergeText error = %v, want root-only refusal", err)
			}
		})
	}
}

func TestCollectionElementFieldsParticipateInPolicyCoverage(t *testing.T) {
	keys := settings.KnownKeys(sliceRootOnlySchema{})
	if len(keys) != 1 || keys[0].Name != "node" || !keys[0].RootOnly {
		t.Fatalf("slice parent policy = %#v, want root-only node", keys)
	}

	type unsafeElement struct {
		CacheFile string `toml:"cache_file"`
	}
	type unsafeCollection struct {
		Future []unsafeElement `toml:"future"`
	}
	err := settings.ValidatePolicyCoverage(unsafeCollection{})
	if err == nil || !strings.Contains(err.Error(), "future.cache_file") {
		t.Fatalf("slice element escaped coverage: %v", err)
	}
}
