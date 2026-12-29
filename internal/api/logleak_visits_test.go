package api

import (
	"fmt"
	"maps"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/BSVanon/Anvil/internal/testlog"
	"github.com/stretchr/testify/require"
)

var logLeakVisits baselineVisits

type baselineVisits struct {
	mu     sync.Mutex
	seen   map[string]bool
	active map[string]bool
}

func (v *baselineVisits) visit(key string) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.seen == nil {
		v.seen = make(map[string]bool)
	}
	v.seen[key] = true
}

var logLeakCaseName = regexp.MustCompile(`^TestLogLeakGT([0-9]+)`)

func (v *baselineVisits) start(testName string) {
	// The counted route suite records its rows under GT-7.
	if strings.HasPrefix(testName, "TestLogLeakGT5GT6GT7RoutePaths/") {
		testName = "TestLogLeakGT7"
	}
	if match := logLeakCaseName.FindStringSubmatch(testName); match != nil {
		v.mu.Lock()
		defer v.mu.Unlock()
		if v.active == nil {
			v.active = make(map[string]bool)
		}
		v.active["GT-"+match[1]] = true
	}
}

func baselineCase(key string) string {
	group, _, _ := strings.Cut(key, "/")
	return group
}

// The API case IDs span multiple top-level Go tests. Check after m.Run so
// those tests share coverage, and only require entries for cases that ran.
func (v *baselineVisits) unvisited(known map[string][]testlog.Known) []string {
	active := maps.Clone(v.active)
	if active == nil {
		active = make(map[string]bool)
	}
	for key := range v.seen {
		active[baselineCase(key)] = true
	}
	var missing []string
	for _, key := range slices.Sorted(maps.Keys(known)) {
		if active[baselineCase(key)] && !v.seen[key] {
			for _, entry := range known[key] {
				missing = append(missing, fmt.Sprintf("orphaned baseline %q: %s %s (%s)", key, entry.Surface, entry.Kind, entry.Detail))
			}
		}
	}
	return missing
}

func TestMain(m *testing.M) {
	testlog.OnStart = logLeakVisits.start
	status := m.Run()
	for _, orphan := range logLeakVisits.unvisited(logLeakKnown) {
		fmt.Fprintln(os.Stderr, orphan)
		status = 1
	}
	os.Exit(status)
}

func TestLogLeakBaselineVisits(t *testing.T) {
	const removed = "GT-1/group"
	visits := new(baselineVisits)
	t.Run("with", func(*testing.T) {
		visits.start("TestLogLeakGT1GR1InheritedAttributes/with")
		visits.visit("GT-1/with")
	})
	// Simulate removing GT-1/group. GT-2 did not run under this filter.
	baseline := map[string][]testlog.Known{
		"GT-1/with": {knownLogLeak("path", "inherited request attribute", "fixture")},
		removed:     {knownLogLeak("path", "grouped inherited request attribute", "fixture")},
		"GT-2":      {knownLogLeak("query", "dependency topic field", "fixture")},
	}
	require.Equal(t, []string{`orphaned baseline "GT-1/group": log path (grouped inherited request attribute)`}, visits.unvisited(baseline))
	visits.visit(removed)
	require.Empty(t, visits.unvisited(baseline))
}
