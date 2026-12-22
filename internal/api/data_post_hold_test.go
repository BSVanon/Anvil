package api

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/BSVanon/Anvil/internal/sidecar"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/stretchr/testify/require"
)

func boundFilterRegistry(t *testing.T, dir, topic string, asked *atomic.Int32) *sidecar.Registry {
	t.Helper()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked.Add(1)
		_, _ = io.WriteString(w, `{"admit":true}`)
	}))
	t.Cleanup(upstream.Close)
	reg := sidecar.New(dir, nil)
	entry := sidecar.DefaultEntry("filter", upstream.URL)
	entry.EnvelopeTopics = []string{topic}
	require.NoError(t, reg.Add(entry))
	return reg
}

func postEnvelope(t *testing.T, srv *Server, env *envelope.Envelope) *httptest.ResponseRecorder {
	t.Helper()
	var body bytes.Buffer
	encoder := json.NewEncoder(&body)
	encoder.SetEscapeHTML(false) // a client may send '<' unescaped
	require.NoError(t, encoder.Encode(env))
	req := httptest.NewRequest("POST", "/data", &body)
	req.Header.Set("Authorization", "Bearer test-token")
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)
	return w
}

func signedEnvelope(t *testing.T, topic, payload string) *envelope.Envelope {
	t.Helper()
	key, err := ec.NewPrivateKey()
	require.NoError(t, err)
	env := &envelope.Envelope{Type: "data", Topic: topic, Payload: payload, Durable: true, Timestamp: time.Now().Unix()}
	env.Sign(key)
	return env
}

// Item 6 (review N5): an envelope whose filter request would exceed the cap
// gets a permanent fixed refusal: a distinct code and no Retry-After.
func TestPostDataOversizeEnvelopeIsPermanentlyRefused(t *testing.T) {
	const topic = "data:oversize"
	srv := testServer(t)
	var asked atomic.Int32
	srv.SetSidecars(boundFilterRegistry(t, t.TempDir(), topic, &asked))
	env := signedEnvelope(t, topic, strings.Repeat("<", envelope.FilterRequestLimit/5))
	require.False(t, env.FitsFilterRequest())
	w := postEnvelope(t, srv, env)
	require.Equal(t, http.StatusRequestEntityTooLarge, w.Code, w.Body.String())
	require.Empty(t, w.Header().Get("Retry-After"))
	require.Contains(t, w.Body.String(), `"`+sidecar.EnvelopeTooLargeCode+`"`)
	require.NotContains(t, w.Body.String(), sidecar.FilterUnavailableCode)
	require.Zero(t, asked.Load())
	require.Zero(t, srv.envelopeStore.CountDurable())

	small := postEnvelope(t, srv, signedEnvelope(t, topic, "fits"))
	require.Equal(t, http.StatusOK, small.Code, small.Body.String())
}

// Item 4: a topic held after a state fault is refused retryably on
// POST /data without asking any filter.
func TestPostDataHeldTopicAfterStateFault(t *testing.T) {
	const topic = "data:held"
	dir := t.TempDir()
	var asked atomic.Int32
	boundFilterRegistry(t, dir, topic, &asked)
	require.NoError(t, os.Remove(filepath.Join(dir, "sidecar-state.json")))
	restarted := sidecar.New(dir, nil)
	require.Error(t, restarted.Load())
	srv := testServer(t)
	srv.SetSidecars(restarted)
	w := postEnvelope(t, srv, signedEnvelope(t, topic, "held body"))
	require.Equal(t, http.StatusServiceUnavailable, w.Code, w.Body.String())
	require.Equal(t, "3", w.Header().Get("Retry-After"))
	require.Contains(t, w.Body.String(), `"`+sidecar.FilterUnavailableCode+`"`)
	require.Zero(t, asked.Load())
	require.Zero(t, srv.envelopeStore.CountDurable())
	other := postEnvelope(t, srv, signedEnvelope(t, "data:unheld", "free"))
	require.Equal(t, http.StatusOK, other.Code, other.Body.String())
}
