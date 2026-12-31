package api

import (
	"maps"
	"net/http"
	"slices"
	"testing"

	"github.com/BSVanon/Anvil/internal/testlog"
	"github.com/stretchr/testify/require"
)

func checkLogLeakRouteClasses(t *testing.T, covered map[string]bool) {
	t.Helper()
	counts, problems := logLeakRouteClassProblems(logLeakRoutes, covered)
	for _, err := range problems {
		t.Error(err)
	}
	t.Logf("API and admin: %d no_input, %d local, %d upstream", counts[testlog.NoInput], counts[testlog.Local], counts[testlog.Upstream])
}

func logLeakRouteClassProblems(rows map[string]logLeakRoute, covered map[string]bool) (map[testlog.RouteClass]int, []error) {
	counts := make(map[testlog.RouteClass]int)
	var problems []error
	for _, pattern := range slices.Sorted(maps.Keys(rows)) {
		row := rows[pattern]
		counts[row.class]++
		if err := testlog.CheckRouteClass(pattern, row.class, row.localStore, covered[pattern]); err != nil {
			problems = append(problems, err)
		}
	}
	return counts, problems
}

func TestLogLeakGT13GR6UpstreamNeedsExecutedCoverage(t *testing.T) {
	const pattern = "GET /upstream-without-probe/{value}"
	mux := http.NewServeMux()
	mux.HandleFunc(pattern, http.NotFound)
	rows := make(map[string]logLeakRoute)
	for _, registered := range testlog.MuxPatterns(t, mux) {
		rows[registered] = logLeakRoute{class: testlog.Upstream, body: noBody}
	}
	_, problems := logLeakRouteClassProblems(rows, nil)
	require.Len(t, problems, 1)
	require.EqualError(t, problems[0], pattern+": upstream route lacks a counted success probe")
}
