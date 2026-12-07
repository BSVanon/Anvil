package declared

import (
	"os"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/declared/differential"
)

// docPlainText returns doc.go's package comment with the comment markers
// removed and every run of whitespace folded to one space, so a sentence can
// be matched regardless of where the source wraps it.
func docPlainText(t *testing.T) string {
	t.Helper()
	source, err := os.ReadFile("doc.go")
	if err != nil {
		t.Fatal(err)
	}
	var words []string
	for _, line := range strings.Split(string(source), "\n") {
		if strings.HasPrefix(line, "//") {
			words = append(words, strings.Fields(strings.TrimPrefix(line, "//"))...)
		}
	}
	return strings.Join(words, " ")
}

// The query body may have surrounding whitespace but need not: a body such as
// {} is inside the contract. Dropping "optional" would make the documentation
// say whitespace is required.
func TestDocQueryBodyWhitespaceIsOptional(t *testing.T) {
	text := docPlainText(t)
	const want = "one JSON object of at most 16 KiB with optional surrounding whitespace."
	if !strings.Contains(text, want) {
		t.Fatalf("doc.go lost the query-body sentence %q", want)
	}
	if strings.Contains(text, "16 KiB with surrounding whitespace") {
		t.Fatal("doc.go says the query body has surrounding whitespace without \"optional\"")
	}
}

// Every Intended-bounds entry must be backed by at least one differential
// vector, unless the entry itself states that no vector carries it. This is
// the reverse of the check that every vector bound is documented.
func TestDocIntendedBoundsAreEachBackedByAVector(t *testing.T) {
	files, err := differential.Load("testdata/differential")
	if err != nil {
		t.Fatal(err)
	}
	used := map[string]bool{}
	for _, file := range files {
		for _, test := range file.Cases {
			if test.Bound != "" {
				used[test.Bound] = true
			}
		}
	}
	source, err := os.ReadFile("doc.go")
	if err != nil {
		t.Fatal(err)
	}
	entries := map[string]string{}
	var current string
	inSection := false
	for _, line := range strings.Split(string(source), "\n") {
		switch {
		case line == "// # Intended bounds":
			inSection = true
		case inSection && strings.HasPrefix(line, "// # "):
			inSection = false
		case inSection && strings.HasPrefix(line, "//   - "):
			entry := strings.TrimPrefix(line, "//   - ")
			name, _, _ := strings.Cut(entry, ". ")
			current = name
			entries[name] = entry
		case inSection && current != "" && strings.HasPrefix(line, "//     "):
			entries[current] += " " + strings.TrimSpace(strings.TrimPrefix(line, "//"))
		case inSection && !strings.HasPrefix(line, "//   "):
			current = ""
		}
	}
	if len(entries) == 0 {
		t.Fatal("doc.go names no intended bounds")
	}
	for name, text := range entries {
		if name == "index value key over 64 KiB" {
			t.Fatalf("doc.go restored the inaccurate intended bound %q", name)
		}
		if !used[name] && !strings.Contains(text, "No vector carries it.") {
			t.Errorf("intended bound %q is carried by no vector and does not say so", name)
		}
	}
	for name := range used {
		if _, ok := entries[name]; !ok {
			t.Errorf("vector bound %q is not an intended bound", name)
		}
	}
}
