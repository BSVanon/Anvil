package operations

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

func TestDeclarationFilenameLimitThroughWriter(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "topics")
	manager := "tm_" + strings.Repeat("a", 232)
	_, fingerprint, err := Add(namedDeclaration(manager, "ls_neutral"), dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	state := List(dir, nil)
	if len(state.Loaded) != 1 || state.Loaded[0].Manager != manager ||
		state.Loaded[0].File != manager+".json" || state.Loaded[0].Fingerprint != fingerprint || len(state.Refused) != 0 {
		t.Fatalf("load after write: %+v", state)
	}

	_, _, err = Add(namedDeclaration(manager+"a", "ls_over"), dir, nil)
	var refusal *RefusalError
	if !errors.As(err, &refusal) || refusal.Code != "bad_name" || !strings.Contains(refusal.Message, "235-byte declaration file-name limit") {
		t.Fatalf("oversized name: %v", err)
	}
}

func TestRemoveDeclarationNameLimitDiagnostic(t *testing.T) {
	manager := "tm_" + strings.Repeat("a", 233)
	err := Remove(manager, t.TempDir())
	const want = "bad_name: name must follow BRC-87 and fit the 235-byte declaration file-name limit"
	var refusal *RefusalError
	if !errors.As(err, &refusal) || refusal.Error() != want {
		t.Fatalf("remove oversized name: %v, want %q", err, want)
	}
	if err := Remove("tm_a__b", t.TempDir()); err == nil || err.Error() != "bad_name: manager name is invalid" {
		t.Fatalf("remove malformed name: %v", err)
	}
}
