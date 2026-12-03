package health

import (
	"slices"
	"testing"
)

func TestDeclaredReindexSuggestionsAreReplacedAndSorted(t *testing.T) {
	registry := New()
	registry.SetDeclaredReindexSuggested([]string{"tm_zeta", "tm_alpha"})
	if got := registry.Snapshot().DeclaredReindexSuggested; !slices.Equal(got, []string{"tm_alpha", "tm_zeta"}) {
		t.Fatalf("suggestions=%v", got)
	}
	registry.SetDeclaredReindexSuggested(nil)
	if got := registry.Snapshot().DeclaredReindexSuggested; got != nil {
		t.Fatalf("suggestions after clear=%v", got)
	}
}
