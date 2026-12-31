package api

import (
	"crypto/rand"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/capbox"
	"github.com/BSVanon/Anvil/internal/counters"
	"github.com/BSVanon/Anvil/internal/testlog"
	authhttp "github.com/bsv-blockchain/go-sdk/auth/clients/authhttp"
	"github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/stretchr/testify/require"
)

type logLeakBoxCall struct {
	t             *testing.T
	id            string
	s             testlog.Sentinels
	capture       *testlog.Capture
	inner         bool
	freshWrite    logLeakFreshWrite
	successHeader http.Header
	requestPath   string
}

// Run after handler construction, before starting the measured request.
// The callback tracks new store values before the request can expose them.
type logLeakFreshWrite func(string)

func (write logLeakFreshWrite) beforeRequest() {
	if write != nil {
		write(strings.ToLower(rand.Text()))
	}
}

type logLeakBoxVariant func(call *logLeakBoxCall, success bool) int

func logLeakBoxProbe(repeatInner bool, run logLeakBoxVariant) logLeakCountedProbe {
	return func(t *testing.T, checks *logLeakProbeChecks) {
		for _, variant := range []struct {
			name           string
			success, inner bool
		}{
			{"success", true, false},
			{"refusal", false, false},
			{"inner success", true, true},
			{"inner refusal", false, true},
		} {
			if variant.inner && !repeatInner {
				continue
			}
			checks.runStep(t, variant.name, !variant.success, func(t *testing.T) {
				id := t.Name()
				call := &logLeakBoxCall{t: t, id: id, s: testlog.For(id), capture: testlog.Start(t), inner: variant.inner}
				count := run(call, variant.success)
				if variant.success {
					require.Equal(t, 1, count, "successful helper visits")
				} else {
					require.Zero(t, count, "successful helper visits on refusal")
				}
				if variant.success {
					checks.success(t, call.successHeader, count)
				}
			})
		}
	}
}

type logLeakBoxJSON = map[string]any

func (c *logLeakBoxCall) request(srv *Server, owner wallet.Interface, method, path, body string, headers http.Header) queueAnswer {
	c.t.Helper()
	c.requestPath = path
	handler := srv.Handler()
	target := "https://node.invalid" + path + "?probe=" + c.s.Query
	send := testlog.TransportFunc(func(r *http.Request) (*http.Response, error) {
		if owner == nil {
			setLogLeakHeaders(r, c.s)
			for name, values := range headers {
				r.Header[name] = values
			}
		}
		if owner == nil {
			auditLogLeakRequest(c.t, r, &c.s)
		}
		w := httptest.NewRecorder()
		if c.inner {
			logLeakOHTTP(c.t, srv, handler, r, w)
		} else {
			handler.ServeHTTP(w, r)
		}
		return w.Result(), nil
	})
	req := httptest.NewRequestWithContext(c.t.Context(), method, target, strings.NewReader(body))
	if owner == nil {
		res, err := send.RoundTrip(req)
		require.NoError(c.t, err)
		return queueAnswer{code: res.StatusCode, header: res.Header, body: []byte(logLeakResponse(c.t, res))}
	}

	wire := &logLeakSignedHeaders{path: path, t: c.t, sentinels: &c.s}
	client := authhttp.New(owner, authhttp.WithHttpClientTransport(wire.wrap(send)), authhttp.WithoutLogging())
	signed := map[string]string{"content-type": "application/json"}
	for name, values := range headers {
		require.Len(c.t, values, 1)
		signed[strings.ToLower(name)] = values[0]
	}
	c.freshWrite.beforeRequest()
	res, err := client.Fetch(c.t.Context(), target, &authhttp.SimplifiedFetchRequestOptions{
		Method: method, Body: []byte(body), Headers: signed,
	})
	require.NoError(c.t, err)
	checkLogLeak(c.t, c.id+"/authenticated headers", wire.findings(c.t, c.s, res.Header, srv.identityPub))
	return queueAnswer{code: res.StatusCode, header: wire.wire, body: []byte(logLeakResponse(c.t, res))}
}

func logLeakBoxMarshal(t *testing.T, value any) string {
	t.Helper()
	body, err := json.Marshal(value)
	require.NoError(t, err)
	return string(body)
}

func (c *logLeakBoxCall) ownerRequest(q *queueRig, owner wallet.Interface, path string, payload logLeakBoxJSON) queueAnswer {
	c.t.Helper()
	return c.request(q.srv, owner, http.MethodPost, path, logLeakBoxMarshal(c.t, payload), nil)
}

func (c *logLeakBoxCall) checkPrivacy(answer queueAnswer, bodyFindings []testlog.Finding) {
	c.t.Helper()
	findings := c.s.InOutput(c.capture.Finish())
	findings = append(findings, c.s.InHeaders(answer.header)...)
	checkLogLeak(c.t, c.id, append(findings, bodyFindings...))
}

func (c *logLeakBoxCall) accept(answer queueAnswer, fields logLeakBoxJSON) {
	c.t.Helper()
	want := logLeakBoxMarshal(c.t, fields)
	c.checkPrivacy(answer, nil)
	require.Equal(c.t, http.StatusOK, answer.code, "%s", answer.body)
	c.successHeader = answer.header
	var values [2]any
	for i, raw := range []string{want, string(answer.body)} {
		decoder := json.NewDecoder(strings.NewReader(raw))
		decoder.UseNumber()
		require.NoError(c.t, decoder.Decode(&values[i]))
	}
	require.Equal(c.t, values[0], values[1])
	// The exact expected object limits sentinel echoes to its explicit values.
	// Compare occurrences too, including request values encoded by the handler.
	bodyFindings := c.s.Find("body", string(answer.body))
	require.ElementsMatch(c.t, c.s.Find("body", want), bodyFindings)
}

func logLeakBoxResponseField(t *testing.T, answer queueAnswer, name string) string {
	t.Helper()
	require.Equal(t, http.StatusOK, answer.code, "%s", answer.body)
	var fields map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(answer.body, &fields))
	var value string
	require.NoError(t, json.Unmarshal(fields[name], &value))
	require.NotEmpty(t, value)
	return value
}

func logLeakBoxItemCount(t *testing.T, answer queueAnswer, path ...string) int {
	t.Helper()
	require.Equal(t, http.StatusOK, answer.code, "%s", answer.body)
	raw := json.RawMessage(answer.body)
	for _, name := range path {
		var object map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(raw, &object))
		raw = object[name]
	}
	var entries []json.RawMessage
	require.NoError(t, json.Unmarshal(raw, &entries))
	return len(entries)
}

func logLeakBoxCounter(name string) uint64 {
	return counters.Default.Operator().Families[name].Total
}

// countLogLeakHomeEvents measures real mutations at the store's publication
// boundary. Install it after seeding, so fixture writes cannot count.
func countLogLeakHomeEvents(store *capbox.Store, owner string) *[]capbox.HomeEvent {
	var events []capbox.HomeEvent
	store.SetHomeHook(func(event capbox.HomeEvent) {
		if event.Owner == owner {
			events = append(events, event)
		}
	})
	return &events
}

// logLeakReadClock counts calls to a store's injected clock from a specific
// read. The other store calls made by the request cannot satisfy this witness.
type logLeakReadClock struct {
	now    func() time.Time
	target string
	calls  int
}

func (c *logLeakReadClock) arm(method any) {
	c.target = runtime.FuncForPC(reflect.ValueOf(method).Pointer()).Name()
	c.calls = 0
}

func (c *logLeakReadClock) read() time.Time {
	if c.target != "" {
		var pcs [16]uintptr
		n := runtime.Callers(2, pcs[:])
		frames := runtime.CallersFrames(pcs[:n])
		for {
			frame, more := frames.Next()
			if frame.Function == c.target {
				c.calls++
				break
			}
			if !more {
				break
			}
		}
	}
	return c.now()
}

func (c *logLeakReadClock) witness(t *testing.T, want int) int {
	t.Helper()
	require.Equal(t, want, c.calls, "%s clock calls", c.target)
	return 1
}
