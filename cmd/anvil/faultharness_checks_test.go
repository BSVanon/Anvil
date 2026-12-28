package main

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestFaultHarnessChecks(t *testing.T) {
	t.Run("lateInfrastructureFailure", func(t *testing.T) {
		violation := faultViolation{"rule-a", "fixture assertion"}
		for _, later := range []error{context.DeadlineExceeded, errors.New("finalize failed"), errors.New("malformed fixture")} {
			observed, err := faultClassify(faultKeepViolation(violation, later), []string{"rule-a"})
			require.Equal(t, violation, observed["rule-a"])
			require.ErrorIs(t, err, later)
		}
		observed, err := faultClassify(faultKeepViolation(violation, faultViolation{"rule-b", "second rule"}), []string{"rule-a", "rule-b"})
		require.NoError(t, err)
		require.Len(t, observed, 2)
	})

	t.Run("unvisitedPair", func(t *testing.T) {
		visited := faultPair{"trace", "tm_fixture"}
		misspelled := faultPair{"trace", "tm_fixtuer"}
		suite := faultSuite{
			registered: map[faultPair]bool{visited: true, misspelled: true},
			visited:    map[faultPair]bool{visited: true},
		}
		require.Empty(t, suite.audit(true))
		errs := suite.audit(false)
		require.Len(t, errs, 1)
		require.ErrorContains(t, errs[0], "unvisited pair trace/tm_fixtuer")

		suite.pending = map[faultPair]faultExpectation{misspelled: {}}
		delete(suite.registered, misspelled)
		errs = suite.audit(true)
		require.Len(t, errs, 1)
		require.ErrorContains(t, errs[0], "unregistered pending pair trace/tm_fixtuer")
	})
}
