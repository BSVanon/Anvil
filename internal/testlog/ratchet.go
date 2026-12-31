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
	for _, entry := range entries {
		if problem := knownOwnerProblem(entry.Owner); problem != "" {
			panic(testName + ": " + problem)
		}
	}
	supplementalKnown[testName] = append(supplementalKnown[testName], entries...)
}

// RequireKnownOwners pins the G2-T baseline to its remaining owner, 1.1.
// PLAN.md's v3.12.0 release row lists its child slices 1.1a and 1.1b.
func RequireKnownOwners(t *testing.T, known map[string][]Known) {
	t.Helper()
	for _, list := range []map[string][]Known{known, supplementalKnown} {
		for probe, entries := range list {
			for _, entry := range entries {
				if problem := knownOwnerProblem(entry.Owner); problem != "" {
					t.Errorf("%s: %s", probe, problem)
				}
			}
		}
	}
}

func knownOwnerProblem(owner string) string {
	if owner == "1.1" {
		return ""
	}
	return fmt.Sprintf("known hit owner %q is outside the accepted v3.12.0 owner set {1.1}", owner)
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
		if problem := knownOwnerProblem(entry.Owner); problem != "" {
			problems = append(problems, problem)
		}
		if entry.Detail == "" {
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
