package api

import (
	"net/http"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/testlog"
	"github.com/stretchr/testify/require"
)

type logLeakRequestValue = testlog.RequestValue

// Audit the application request before transport framing adds its own values.
func auditLogLeakRequest(t *testing.T, r *http.Request, s *testlog.Sentinels) []logLeakRequestValue {
	t.Helper()
	values, err := logLeakRequestValues(r, *s)
	require.NoError(t, err)
	require.NoError(t, checkLogLeakRequestValues(values, *s))
	watchLogLeakOuterResponse(t, r, s)
	return values
}

func validateLogLeakRequest(r *http.Request, s testlog.Sentinels) error {
	values, err := logLeakRequestValues(r, s)
	if err != nil {
		return err
	}
	return checkLogLeakRequestValues(values, s)
}

func checkLogLeakRequestValues(values []logLeakRequestValue, s testlog.Sentinels) error {
	// The closed alert request object only accepts configured target names.
	return testlog.CheckRequestValues(values, s, logLeakFixedRequestValues, map[logLeakRequestValue]string{logLeakAlertTargetValue: "query"})
}

func logLeakRequestValues(r *http.Request, s testlog.Sentinels) ([]logLeakRequestValue, error) {
	return testlog.RequestValues(r, s, logLeakRequestPattern(r))
}

func registerLogLeakBinaryRequest(s *testlog.Sentinels, body []byte) {
	testlog.RegisterBinaryRequest(s, body)
}

// Match the path even when the probe intentionally sends the wrong method.
func logLeakRequestPattern(r *http.Request) string {
	if r.Pattern != "" {
		return r.Pattern
	}
	_, pattern := logLeakAuditMux.Handler(r)
	if pattern == "/svc/" && r.URL.Path != pattern {
		return "/svc/{service}/{forwarded...}"
	}
	return pattern
}

var logLeakAuditMux *http.ServeMux

func init() {
	mux := http.NewServeMux()
	registered := make(map[string]bool)
	for row := range logLeakRoutes {
		_, path, qualified := strings.Cut(row, " ")
		if !qualified {
			path = row
		}
		if !registered[path] {
			mux.HandleFunc(path, http.NotFound)
			registered[path] = true
		}
	}
	logLeakAuditMux = mux
}
