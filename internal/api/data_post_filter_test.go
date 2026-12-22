package api

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/BSVanon/Anvil/internal/sidecar"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/stretchr/testify/require"
)

func TestPostDataEnvelopeFilter(t *testing.T) {
	for _, outcome := range []string{"allow", "refuse", "down", "timeout"} {
		t.Run(outcome, func(t *testing.T) {
			const topic = "data:filter"
			const privateName = "private-filter"
			const privateBody = "envelope body must stay out of logs"
			srv := testServer(t)
			var logs bytes.Buffer
			srv.logger = slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
			questions := make(chan []byte, 1)
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assertBody, _ := io.ReadAll(r.Body)
				questions <- assertBody
				if r.URL.Path != "/decision/anvil/admit-envelope" || r.Method != http.MethodPost ||
					r.Header.Get(sidecar.HeaderSignature) == "" {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				switch outcome {
				case "timeout":
					select {
					case <-r.Context().Done():
					case <-time.After(5 * time.Second):
					}
				case "refuse":
					_, _ = io.WriteString(w, `{"admit":false}`)
				default:
					_, _ = io.WriteString(w, `{"admit":true}`)
				}
			}))
			t.Cleanup(upstream.Close)
			reg := sidecar.New(t.TempDir(), nil)
			entry := sidecar.DefaultEntry(privateName, upstream.URL)
			entry.BasePath, entry.EnvelopeTopics = "/decision", []string{topic}
			require.NoError(t, reg.Add(entry))
			srv.SetSidecars(reg)
			if outcome == "down" {
				upstream.Close()
			}

			key, err := ec.NewPrivateKey()
			require.NoError(t, err)
			env := &envelope.Envelope{Type: "data", Topic: topic, Payload: privateBody, Durable: true, Timestamp: time.Now().Unix()}
			env.Sign(key)
			body, err := env.Marshal()
			require.NoError(t, err)
			req := httptest.NewRequest("POST", "/data", bytes.NewReader(body))
			req.Header.Set("Authorization", "Bearer test-token")
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			srv.Handler().ServeHTTP(w, req)

			if outcome == "allow" {
				require.Equal(t, http.StatusOK, w.Code, w.Body.String())
				require.Equal(t, 1, srv.envelopeStore.CountDurable())
			} else {
				require.Equal(t, http.StatusServiceUnavailable, w.Code, w.Body.String())
				require.Equal(t, "3", w.Header().Get("Retry-After"))
				var payload map[string]json.RawMessage
				require.NoError(t, json.Unmarshal(w.Body.Bytes(), &payload))
				require.Contains(t, w.Body.String(), `"ERR_SIDECAR_FILTER_UNAVAILABLE"`)
				for _, secret := range []string{privateName, privateBody, upstream.URL, "/decision"} {
					require.NotContains(t, w.Body.String(), secret)
					require.NotContains(t, logs.String(), secret)
				}
				require.Zero(t, srv.envelopeStore.CountDurable())
			}
			if outcome != "down" {
				select {
				case question := <-questions:
					require.JSONEq(t, string(body), string(question))
				default:
					t.Fatal("side-car did not receive an envelope decision")
				}
			}
		})
	}
}
