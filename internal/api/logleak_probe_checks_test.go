package api

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
)

// Each required step earns credit inside its own subtest. In particular, Run
// returns true for a filtered subtest, so its return value is insufficient.
type logLeakProbeChecks struct {
	pattern                               string
	row                                   logLeakRoute
	required, passed, successes, refusals int
	wrapHandler                           func(*Server, http.Handler) http.Handler
}

func (c *logLeakProbeChecks) run(t *testing.T, name string, check func(*testing.T)) {
	c.runStep(t, name, false, check)
}

// A refusal may report a failed downstream operation in an HTTP 200 body.
func (c *logLeakProbeChecks) runStep(t *testing.T, name string, refusal bool, check func(*testing.T)) {
	c.required++
	t.Run(name, func(t *testing.T) {
		ran := false
		t.Cleanup(func() {
			if ran && !t.Failed() && !t.Skipped() {
				c.passed++
				if refusal {
					c.refusals++
				}
			}
		})
		check(t)
		ran = true
	})
}

func (c *logLeakProbeChecks) success(t *testing.T, header http.Header, visits int) {
	t.Helper()
	media := c.row.successMedia
	if media == "" {
		media = "application/json"
	}
	require.Equal(t, []string{media}, header.Values("Content-Type"), "counted success media type for %s", c.pattern)
	require.Positive(t, visits, "counted success helper visits")
	c.successes++
}

func (c *logLeakProbeChecks) complete() bool {
	return c.required > 0 && c.required == c.passed && c.successes > 0 && c.refusals > 0
}
