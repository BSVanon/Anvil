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
	return func(t *testing.T, record func(int)) {
		for _, variant := range []string{"success", "helper error"} {
			t.Run(variant, func(t *testing.T) {
				logLeakEnvelopeCall(t, route, variant, record)
			})
		}
	}
}

func logLeakEnvelopeCall(t *testing.T, route, variant string, record func(int)) {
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
	env := &envelope.Envelope{Type: "data", Topic: s.Query, Payload: fmt.Sprintf(`{"value":%q}`, s.Body), TTL: 60, Timestamp: time.Now().Unix()}
	env.Sign(key)

	body, err := env.Marshal()
	require.NoError(t, err)
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, route, bytes.NewReader(body))
	setLogLeakHeaders(req, s)
	req.Header.Set("Authorization", "Bearer test-token")
	w := httptest.NewRecorder()
	server.Handler().ServeHTTP(w, req)
	recorded := stub.recorded()
	require.Len(t, recorded, 1, "real envelope filter visits")
	require.Equal(t, http.MethodPost, recorded[0].method)
	require.Equal(t, "/anvil/admit-envelope", recorded[0].path)
	require.Contains(t, string(recorded[0].body), s.Query)
	require.Contains(t, string(recorded[0].body), s.Body)
	require.Equal(t, "application/json", w.Header().Get("Content-Type"))
	if variant == "helper error" {
		require.Equal(t, http.StatusServiceUnavailable, w.Code)
		require.Equal(t, "3", w.Header().Get("Retry-After"))
		requireLogLeakJSONEq(t, fmt.Sprintf(`{"status":"error","code":%q,"description":%q,"error":%q}`,
			sidecar.FilterUnavailableCode, sidecar.FilterUnavailableMessage, sidecar.FilterUnavailableMessage), w.Body.String())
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
		record(len(recorded))
		return
	}
	checkLogLeak(t, id, logLeakAnswerFindings(t, s, capture, w, nil))
}
