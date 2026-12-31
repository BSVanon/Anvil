package api

import (
	"net/http"
	"testing"

	"github.com/BSVanon/Anvil/internal/testlog"
)

type logLeakProbeChecks struct {
	pattern string
	row     logLeakRoute
	testlog.ProbeChecks
	wrapHandler func(*Server, http.Handler) http.Handler
}

func (c *logLeakProbeChecks) run(t *testing.T, name string, check func(*testing.T)) {
	c.runStep(t, name, false, check)
}

func (c *logLeakProbeChecks) runStep(t *testing.T, name string, refusal bool, check func(*testing.T)) {
	c.Run(t, name, refusal, check)
}

func (c *logLeakProbeChecks) success(t *testing.T, header http.Header, visits int) {
	t.Helper()
	media := c.row.successMedia
	if media == "" {
		media = "application/json"
	}
	c.Success(t, header, media, visits)
}

func (c *logLeakProbeChecks) complete() bool {
	return c.Complete()
}
