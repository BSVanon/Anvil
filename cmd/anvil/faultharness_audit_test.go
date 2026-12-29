package main

import (
	"errors"
	"flag"
	"fmt"
	"slices"
	"strings"
	"testing"
)

type faultPair struct {
	caseID, subject string
}

type faultExpectation struct {
	reason    string
	rules     []string
	allowPass bool
}

type faultSuite struct {
	*testing.T
	pending    map[faultPair]faultExpectation
	registered map[faultPair]bool
	visited    map[faultPair]bool
}

func newFaultSuite(t *testing.T, pending map[faultPair]faultExpectation) *faultSuite {
	t.Helper()
	suite := &faultSuite{t, pending, make(map[faultPair]bool), make(map[faultPair]bool)}
	t.Cleanup(func() {
		// Subtest filtering can prevent visits, but registration still runs.
		filtered := strings.Contains(flag.Lookup("test.run").Value.String(), "/")
		for _, err := range suite.audit(filtered) {
			t.Error(err)
		}
	})
	return suite
}

func (s *faultSuite) audit(filtered bool) []error {
	var problems []error
	for pair := range s.pending {
		if !s.registered[pair] {
			problems = append(problems, fmt.Errorf("unregistered pending pair %s/%s", pair.caseID, pair.subject))
		}
	}
	if !filtered {
		for pair := range s.registered {
			if !s.visited[pair] {
				problems = append(problems, fmt.Errorf("unvisited pair %s/%s", pair.caseID, pair.subject))
			}
		}
	}
	return problems
}

func (s *faultSuite) run(id string, subjects, rules []string, run func(*testing.T, string) error) {
	s.Helper()
	for _, subject := range subjects {
		pair := faultPair{id, subject}
		if s.registered[pair] {
			s.Fatalf("duplicate fault pair %s/%s", id, subject)
		}
		s.registered[pair] = true
	}
	s.Run(id, func(t *testing.T) {
		for _, subject := range subjects {
			t.Run(subject, func(t *testing.T) {
				pair := faultPair{id, subject}
				s.visited[pair] = true
				firstByRule, err := faultClassify(run(t, subject), rules)
				if err != nil {
					t.Fatal(err)
				}
				var observed []string
				for _, rule := range rules {
					if violation, ok := firstByRule[rule]; ok {
						t.Log(violation)
						observed = append(observed, rule)
					}
				}
				expected := s.pending[pair]
				if !slices.Equal(observed, expected.rules) && !(expected.allowPass && len(observed) == 0) {
					t.Fatalf("expected %q, observed %q (%s)", expected.rules, observed, expected.reason)
				}
			})
		}
	})
}

// Classify every leaf. Only typed observations can satisfy a pending rule.
func faultClassify(err error, rules []string) (map[string]faultViolation, error) {
	observations := make(map[string]faultViolation)
	var inspect func(error) error
	inspect = func(err error) error {
		switch e := err.(type) {
		case nil:
			return nil
		case faultViolation:
			if !slices.Contains(rules, e.rule) {
				return fmt.Errorf("unexpected rule %s: %w", e.rule, e)
			}
			if _, ok := observations[e.rule]; !ok {
				observations[e.rule] = e
			}
			return nil
		case interface{ Unwrap() []error }:
			var result error
			for _, child := range e.Unwrap() {
				result = errors.Join(result, inspect(child))
			}
			return result
		default:
			return fmt.Errorf("fault harness error: %w", err)
		}
	}
	return observations, inspect(err)
}
