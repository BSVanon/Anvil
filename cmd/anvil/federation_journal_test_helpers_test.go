package main

import (
	"testing"

	"github.com/BSVanon/Anvil/internal/nodepost"
)

func automaticTestEntries(t *testing.T, a *automaticAdverts) []nodepost.Entry {
	t.Helper()
	entries, err := a.poster.Entries()
	if err != nil {
		t.Fatal(err)
	}
	return entries
}

func automaticTestIntent(t *testing.T, a *automaticAdverts, key string) nodepost.Intent {
	t.Helper()
	for _, entry := range automaticTestEntries(t, a) {
		if entry.Key == key && entry.Intent != nil {
			return *entry.Intent
		}
	}
	t.Fatalf("missing advert intent %q", key)
	return nodepost.Intent{}
}
