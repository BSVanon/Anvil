package testlog

import (
	"fmt"
	"maps"
	"net/http"
	"os"
	"slices"
	"testing"
)

type Finding struct {
	Surface, Kind string
}

type Known struct {
	Finding
	Detail, Owner string
}

func (s Sentinels) InOutput(output Output) []Finding {
	found := s.Find("log", output.Log)
	found = append(found, s.Find("stdout", output.Stdout)...)
	return append(found, s.Find("stderr", output.Stderr)...)
}

func (s Sentinels) InHeaders(header http.Header) []Finding {
	var found []Finding
	for _, name := range slices.Sorted(maps.Keys(header)) {
		found = append(found, s.Find("header "+name, name)...)
		for _, value := range header[name] {
			found = append(found, s.Find("header "+name, value)...)
		}
	}
	return found
}

var supplementalKnown = make(map[string][]Known)

// AddKnownOccurrences registers additional occurrences at package init for a
// test whose existing baseline is declared at its Check call.
func AddKnownOccurrences(testName string, entries ...Known) {
	supplementalKnown[testName] = append(supplementalKnown[testName], entries...)
}

// Check requires exact agreement with the baseline in routine runs. Strict
// runs show the underlying privacy failures without granting the baseline.
func Check(t *testing.T, found []Finding, known ...Known) {
	t.Helper()
	known = append(slices.Clone(known), supplementalKnown[t.Name()]...)
	for _, problem := range ratchetProblems(found, known, os.Getenv("ANVIL_LOGLEAK_STRICT") == "1") {
		t.Error(problem)
	}
}

func ratchetProblems(found []Finding, known []Known, strict bool) []string {
	expected := make(map[Finding][]Known, len(known))
	var problems []string
	for _, entry := range known {
		if entry.Owner == "" || entry.Detail == "" {
			problems = append(problems, fmt.Sprintf("invalid known finding: %+v", entry))
		}
		expected[entry.Finding] = append(expected[entry.Finding], entry)
	}
	seen := make(map[Finding]int)
	for _, finding := range found {
		entries := expected[finding]
		index := seen[finding]
		seen[finding]++
		if index >= len(entries) {
			problems = append(problems, fmt.Sprintf("%s exposes %s (new finding)", finding.Surface, finding.Kind))
		} else if strict {
			entry := entries[index]
			problems = append(problems, fmt.Sprintf("%s exposes %s (%s owns %s)", finding.Surface, finding.Kind, entry.Owner, entry.Detail))
		}
	}
	for _, entry := range known {
		if seen[entry.Finding] > 0 {
			seen[entry.Finding]--
			continue
		}
		problems = append(problems, fmt.Sprintf("stale baseline: %s no longer exposes %s (%s)", entry.Surface, entry.Kind, entry.Detail))
	}
	return problems
}
