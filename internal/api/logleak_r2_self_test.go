package api

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"testing"

	"github.com/BSVanon/Anvil/internal/spv"
	"github.com/BSVanon/Anvil/internal/testlog"
	"github.com/stretchr/testify/require"
)

func TestLogLeakResponseCounterexamples(t *testing.T) {
	s := testlog.For(t.Name())
	mutation := os.Getenv("TESTLOG_RESPONSE_COUNTEREXAMPLE")
	if mutation != "" {
		w := httptest.NewRecorder()
		w.Header().Set("Content-Type", "application/json")
		switch mutation {
		case "duplicate code":
			w.WriteHeader(http.StatusRequestEntityTooLarge)
			body := `{"status":"error","code":"WRONG","code":"ERR_OHTTP_REQUEST_TOO_LARGE","description":"too large","error":"too large"}`
			logLeakCodedError(w.Code, "ERR_OHTTP_REQUEST_TOO_LARGE", "too large").check(t, w.Code, w.Header(), body, s)
		case "nested duplicate":
			body := `{"rows":[{"n":1,"\u006e":2}]}`
			logLeakJSONContract(200, "").check(t, w.Code, w.Header(), body, s)
		case "recorder", "engine":
			_, _ = w.WriteString(`{"unterminated":`)
			capture := testlog.Start(t)
			if mutation == "recorder" {
				logLeakAnswerFindings(t, s, capture, w, []string{"txid"})
			} else {
				logLeakEngineFindings(t, s, capture, w, "")
			}
		case "plain 401 header", "plain 402 header":
			path := "/admin/node"
			if mutation == "plain 402 header" {
				path = "/stats"
			}
			logLeakOHTTPRefusals(t, func(next http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path == path {
						w.Header().Set("X-Extra", r.URL.Query().Get("probe"))
					}
					next.ServeHTTP(w, r)
				})
			})
		default:
			t.Fatalf("unknown mutation %q", mutation)
		}
		return
	}
	for _, row := range []struct{ mutation, reason string }{
		{"duplicate code", `duplicate JSON member "code"`},
		{"nested duplicate", `duplicate JSON member "n"`},
		{"recorder", "response declares application/json but contains invalid JSON"},
		{"engine", "response declares application/json but contains invalid JSON"},
		{"plain 401 header", "header X-Extra exposes query (new finding)"},
		{"plain 402 header", "header X-Extra exposes query (new finding)"},
	} {
		t.Run(row.mutation, func(t *testing.T) {
			cmd := exec.Command(os.Args[0], "-test.run=^TestLogLeakResponseCounterexamples$")
			cmd.Env = append(os.Environ(), "TESTLOG_RESPONSE_COUNTEREXAMPLE="+row.mutation)
			out, err := cmd.CombinedOutput()
			require.Error(t, err, "%s", out)
			require.Contains(t, string(out), row.reason)
		})
	}
}

func TestLogLeakRangeDuplicateEcho(t *testing.T) {
	body := []byte(`{"error":"range exceeds local tip","from":1234567,"count":17,"\u0066rom":1234567,"tipHeight":0}`)
	remainder, echoes := logLeakRangeEchoes(t, body, 1234567, 17)
	require.Equal(t, `{"error":"range exceeds local tip"}`, string(remainder))
	require.Equal(t, []testlog.Finding{
		{Surface: "body", Kind: "from"},
		{Surface: "body", Kind: "count"},
		{Surface: "body", Kind: "from"},
	}, echoes)
	require.ErrorContains(t, testlog.ValidateJSON(body), `duplicate JSON member "from"`)
}

func TestLogLeakBEEFDuplicateField(t *testing.T) {
	for _, key := range []string{"beef", "BEEF"} {
		body := fmt.Sprintf(`{"txid":"fixture-id","source":"fixture","%s":"ff","beef":"01","confidence":%q}`, key, spv.ConfidenceSPVVerified)
		require.Error(t, checkLogLeakBEEF([]byte(body), "fixture-id", []byte{1}), key)
	}
}

func TestLogLeakAdminPinCountedClass(t *testing.T) {
	row := logLeakRoutes["PUT /admin/sites/{entry}/pin"]
	require.Equal(t, testlog.Upstream, row.class)
	require.NotNil(t, row.fixture)
	require.ElementsMatch(t, []string{"success", "helper error"}, row.variants)
}
