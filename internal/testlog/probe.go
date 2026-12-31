package testlog

import (
	"crypto/rand"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// Each required step earns credit inside its own subtest. In particular, Run
// returns true for a filtered subtest, so its return value is insufficient.
type ProbeChecks struct {
	required, passed, successes, refusals int
}

// A refusal may report a failed downstream operation in an HTTP 200 body.
func (c *ProbeChecks) Run(t *testing.T, name string, refusal bool, check func(*testing.T)) {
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

// Success checks the declared media type and a witness from the executed path.
func (c *ProbeChecks) Success(t *testing.T, header http.Header, media string, visits int) {
	t.Helper()
	require.Equal(t, []string{media}, header.Values("Content-Type"), "counted success media type")
	c.Reached(t, visits)
}

// Reached records a success with no entity media type, such as a protocol upgrade.
func (c *ProbeChecks) Reached(t *testing.T, visits int) {
	t.Helper()
	require.Positive(t, visits, "counted success helper visits")
	c.successes++
}

func (c *ProbeChecks) Complete() bool {
	return c.Executed() && c.successes > 0 && c.refusals > 0
}

// Executed is also used for local rows whose contract includes no upstream success.
func (c *ProbeChecks) Executed() bool {
	return c.required > 0 && c.required == c.passed
}

// FreshWrite tracks fixture state created after the handler has been constructed.
type FreshWrite func(string)

func (write FreshWrite) BeforeRequest() {
	if write != nil {
		write(strings.ToLower(rand.Text()))
	}
}
