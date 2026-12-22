package api

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/BSVanon/Anvil/internal/sidecar"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/stretchr/testify/require"
)

// NARROW 5: a body refused through POST /data by one binding never reaches
// the binding that replaces it on the same topic.
func TestPostDataReplacedBindingNeverSeesRefusedBody(t *testing.T) {
	const topic = "data:replaced"
	const marker = "signed private body refused by the first binding"
	srv := testServer(t)
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		panic(http.ErrAbortHandler) // unreachable: the outage the replacement recovers
	}))
	t.Cleanup(first.Close)
	var leaked atomic.Bool
	second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), marker) {
			leaked.Store(true)
		}
		_, _ = io.WriteString(w, `{"admit":true}`)
	}))
	t.Cleanup(second.Close)
	reg := sidecar.New(t.TempDir(), nil)
	entry := sidecar.DefaultEntry("first", first.URL)
	entry.EnvelopeTopics = []string{topic}
	require.NoError(t, reg.Add(entry))
	srv.SetSidecars(reg)

	key, err := ec.NewPrivateKey()
	require.NoError(t, err)
	env := &envelope.Envelope{Type: "data", Topic: topic, Payload: marker, Durable: true, Private: true, Timestamp: time.Now().Unix()}
	env.Sign(key)
	body, err := env.Marshal()
	require.NoError(t, err)
	req := httptest.NewRequest("POST", "/data", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer test-token")
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)
	require.Equal(t, http.StatusServiceUnavailable, w.Code)
	require.Zero(t, srv.envelopeStore.CountDurable())

	require.NoError(t, reg.Remove("first"))
	entry = sidecar.DefaultEntry("second", second.URL)
	entry.EnvelopeTopics = []string{topic}
	require.NoError(t, reg.Add(entry))
	recovered := make(chan string, 4)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	probing := make(chan struct{})
	go func() { defer close(done); reg.RunEnvelopeRecovery(ctx, func(topic string) { recovered <- topic }) }()
	go func() { defer close(probing); reg.Run(ctx) }() // the replacement's health probe
	t.Cleanup(func() { cancel(); <-done; <-probing })
	select {
	case got := <-recovered:
		require.Equal(t, topic, got)
	case <-time.After(5 * time.Second):
		t.Fatal("the recovery mark was lost with the old binding")
	}
	require.False(t, leaked.Load(), "the replacement received the earlier refused body")
}
