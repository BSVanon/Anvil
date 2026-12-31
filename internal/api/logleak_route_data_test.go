package api

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/BSVanon/Anvil/internal/sidecar"
	"github.com/BSVanon/Anvil/internal/testlog"
	"github.com/stretchr/testify/require"
)

func logLeakEnvelopePath(route string) logLeakCountedProbe {
	return func(t *testing.T, checks *logLeakProbeChecks) {
		for _, variant := range []string{"success", "helper error"} {
			checks.runStep(t, variant, variant != "success", func(t *testing.T) {
				logLeakEnvelopeCall(t, route, variant, checks)
			})
		}
	}
}

func logLeakEnvelopeCall(t *testing.T, route, variant string, checks *logLeakProbeChecks) {
	t.Helper()
	id := "GT-7/POST " + route + "/" + variant
	s := testlog.For(id)
	s.Query = "fixture:" + s.Query
	capture := testlog.Start(t)
	stub := newSidecarStub(t, func(w http.ResponseWriter, _ sidecarCall) {
		if variant == "helper error" {
			http.Error(w, s.Upstream, http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"admit":true}`)
	})
	registry := sidecar.New(t.TempDir(), nil)
	config := sidecar.DefaultEntry("fixture", stub.server.URL)
	config.EnvelopeTopics = []string{s.Query}
	require.NoError(t, registry.Add(config))
	server := testServer(t)
	defer server.Close()
	server.SetSidecars(registry)
	key, _, _ := newKeyWallet(t)
	server.signingKey = key
	env := &envelope.Envelope{Type: "data", Topic: s.Query, Payload: fmt.Sprintf(`{"value":%q}`, s.Body), TTL: 3457, Timestamp: time.Now().Unix()}
	env.Sign(key)
	s.RegisterExact("envelope TTL", fmt.Sprint(env.TTL))
	s.RegisterExact("envelope timestamp", fmt.Sprint(env.Timestamp))
	s.RegisterExact("envelope signer", env.Pubkey)
	s.RegisterExact("envelope signature", env.Signature)

	body, err := env.Marshal()
	require.NoError(t, err)
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, route, bytes.NewReader(body))
	setLogLeakHeaders(req, s)
	server.authToken = s.Form
	req.Header.Set("Authorization", "Bearer "+s.Form)
	w := httptest.NewRecorder()
	auditLogLeakRequest(t, req, &s)
	server.Handler().ServeHTTP(w, req)
	recorded := stub.recorded()
	require.Len(t, recorded, 1, "real envelope filter visits")
	require.Equal(t, http.MethodPost, recorded[0].method)
	require.Equal(t, "/anvil/admit-envelope", recorded[0].path)
	require.Contains(t, string(recorded[0].body), s.Query)
	require.Contains(t, string(recorded[0].body), s.Body)
	require.Equal(t, "application/json", w.Header().Get("Content-Type"))
	if variant == "helper error" {
		headers := originExposeHeaders.header(false)
		if route == "/node/publish" {
			headers.Del("Access-Control-Expose-Headers")
		}
		headers.Set("Retry-After", "3")
		logLeakCodedError(http.StatusServiceUnavailable, sidecar.FilterUnavailableCode, sidecar.FilterUnavailableMessage).
			withHeaders(headers).check(t, w.Code, w.Result().Header, w.Body.String(), s)
	} else {
		require.Equal(t, http.StatusOK, w.Code)
		signed := ""
		if route == "/node/publish" {
			signed = fmt.Sprintf(`,"signed_by":%q`, env.Pubkey)
		}
		requireLogLeakJSONEq(t, fmt.Sprintf(`{"accepted":true,"topic":%q,"durable":false,"key":%q%s}`,
			env.Topic, env.Key(), signed), w.Body.String())
		// The exact success object above allows the topic and envelope key.
		checkLogLeak(t, id, append(s.InOutput(capture.Finish()), s.InHeaders(w.Result().Header)...))
		checks.success(t, w.Result().Header, len(recorded))
		return
	}
	checkLogLeak(t, id, logLeakAnswerFindings(t, s, capture, w, nil))
}
