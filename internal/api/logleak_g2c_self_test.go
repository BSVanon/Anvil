package api

import (
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"testing"

	"github.com/BSVanon/Anvil/internal/testlog"
	"github.com/stretchr/testify/require"
)

func TestLogLeakG2cMemberRawQuery(t *testing.T) {
	s := testlog.For(t.Name())
	capture := testlog.Start(t)
	target := logLeakMemberGASPTarget("/member/requestSyncResponse", true, s)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		log.Print(r.URL.RawQuery)
		w.WriteHeader(http.StatusNoContent)
	})
	logLeakDirect(t, handler, http.MethodPost, target, "", s)
	var queryFound bool
	for _, hit := range s.InOutput(capture.Finish()) {
		queryFound = queryFound || hit.Kind == "query"
	}
	require.True(t, queryFound, "logging the registration query must expose a sentinel")
}

func TestLogLeakG2cExactNumber(t *testing.T) {
	logLeakG2cRejectedResponse(t, "number", "Not equal")
}

func TestLogLeakG2cSuccessContentType(t *testing.T) {
	logLeakG2cRejectedResponse(t, "media type", "application/json")
}

func logLeakG2cRejectedResponse(t *testing.T, mutation, reason string) {
	t.Helper()
	if os.Getenv("TESTLOG_G2C_RESPONSE") == mutation {
		switch mutation {
		case "number":
			requireLogLeakJSONEq(t, `{"outputIndex":0}`, `{"outputIndex":0.0}`)
		case "media type":
			s := testlog.For(t.Name())
			w := httptest.NewRecorder()
			w.Header().Set("Content-Type", "text/plain")
			body := fmt.Sprintf(`{"name":%q}`, s.Form)
			_, _ = w.WriteString(body)
			requireLogLeakRecorderJSON(t, w, body)
		}
		return
	}
	cmd := exec.Command(os.Args[0], "-test.run=^"+t.Name()+"$")
	cmd.Env = append(os.Environ(), "TESTLOG_G2C_RESPONSE="+mutation)
	out, err := cmd.CombinedOutput()
	require.Error(t, err, "counterexample was accepted: %s", out)
	require.Contains(t, string(out), reason)
}
