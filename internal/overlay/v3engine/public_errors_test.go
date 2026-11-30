package v3engine

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestPublicHandlersUseFixedErrorWording(t *testing.T) {
	h := &Handlers{}
	cases := []struct {
		name, path, body, contentType, topics, topic, want string
		handler                                            http.HandlerFunc
	}{
		{"submit content type", "/submit", "", "application/json", "[]", "", "invalid Content-Type header", h.Submit},
		{"submit topics", "/submit", "", "application/octet-stream", "[not-json", "", "invalid x-topics header", h.Submit},
		{"arc ingest JSON", "/arc-ingest", "{", "application/json", "", "", "invalid arc-ingest body", h.ArcIngest},
		{"lookup JSON", "/lookup", "{", "application/json", "", "", "invalid lookup question", h.Lookup},
		{"GASP JSON", "/requestSyncResponse", "{", "application/json", "", "topic", "invalid JSON", h.RequestSyncResponse},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body))
			r.Header.Set("Content-Type", tc.contentType)
			if tc.topics != "" {
				r.Header.Set("x-topics", tc.topics)
			}
			if tc.topic != "" {
				r.Header.Set("X-BSV-Topic", tc.topic)
			}
			w := httptest.NewRecorder()
			tc.handler(w, r)
			var body errorEnvelope
			if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
				t.Fatalf("decode body: %v", err)
			}
			if w.Code != http.StatusBadRequest || body.Message != tc.want {
				t.Fatalf("got %d %+v, want 400 message %q", w.Code, body, tc.want)
			}
		})
	}
}
