package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/gaspstatus"
	"github.com/BSVanon/Anvil/internal/overlay/lookupguard"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/gasp"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/stretchr/testify/require"
)

type faultLogBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *faultLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *faultLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}

type faultResponse struct {
	Status     int
	Body       json.RawMessage
	Notice     string
	RetryAfter string
	Readiness  http.Header
	Cursor     string
	Truncated  string
	Complete   string
}

func faultRequest(t *testing.T, handler http.Handler, route string, body []byte, topics []string) faultResponse {
	t.Helper()
	return faultRequestWithCursor(t, handler, route, body, topics, "")
}

func faultRequestWithCursor(t *testing.T, handler http.Handler, route string, body []byte, topics []string, cursor string) faultResponse {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, route, bytes.NewReader(body))
	return faultCaptureResponse(t, handler, req, route, topics, cursor)
}

func faultCaptureResponse(t *testing.T, handler http.Handler, req *http.Request, route string, topics []string, cursor string) faultResponse {
	t.Helper()
	req.Header.Set("Content-Type", "application/json")
	if cursor != "" {
		req.Header.Set(lookupguard.CursorHeader, cursor)
	}
	switch route {
	case "/submit", "/overlay/submit":
		req.Header.Set("Content-Type", "application/octet-stream")
		encoded, err := json.Marshal(topics)
		require.NoError(t, err)
		req.Header.Set("X-Topics", string(encoded))
	case "/requestSyncResponse", "/requestForeignGASPNode":
		require.Len(t, topics, 1, "GASP request needs exactly one topic")
		for _, topic := range topics {
			req.Header.Set("X-BSV-Topic", topic)
		}
	}
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	var answer any
	var canonical json.RawMessage
	if w.Body.Len() != 0 {
		decoder := json.NewDecoder(w.Body)
		decoder.UseNumber()
		require.NoError(t, decoder.Decode(&answer), "non-JSON answer from %s (%d)", route, w.Code)
		var extra any
		require.ErrorIs(t, decoder.Decode(&extra), io.EOF, "trailing data from %s (%d)", route, w.Code)
		var err error
		canonical, err = json.Marshal(answer)
		require.NoError(t, err)
	}
	headers := w.Result().Header
	var readiness http.Header
	for name, values := range headers {
		if strings.HasPrefix(strings.ToLower(name), "x-overlay-gasp-") {
			if readiness == nil {
				readiness = make(http.Header)
			}
			readiness[http.CanonicalHeaderKey(name)] = values
		}
	}
	return faultResponse{Status: w.Code, Body: canonical, Notice: headers.Get("X-Overlay-Notice"),
		RetryAfter: headers.Get("Retry-After"), Readiness: readiness,
		Cursor: headers.Get(lookupguard.CursorHeader), Truncated: headers.Get(lookupguard.TruncatedHeader), Complete: headers.Get(lookupguard.CompleteHeader)}
}

type faultQuery struct {
	service string
	body    json.RawMessage
}

func (n *faultNode) lookup(route string, query faultQuery) faultResponse {
	n.t.Helper()
	return n.lookupWithCursor(route, query, "")
}

func (n *faultNode) lookupWithCursor(route string, query faultQuery, cursor string) faultResponse {
	n.t.Helper()
	return faultRequestWithCursor(n.t, n.handler, route, faultLookupBody(n.t, query), nil, cursor)
}

func faultLookupBody(t *testing.T, query faultQuery) []byte {
	t.Helper()
	body, err := json.Marshal(struct {
		Service string          `json:"service"`
		Query   json.RawMessage `json:"query"`
	}{query.service, query.body})
	require.NoError(t, err)
	return body
}

type faultWatch struct {
	topic string
	point transaction.Outpoint
}

type faultStored struct {
	Topic      string
	Outpoint   string
	Found      bool
	Spent      bool
	Score      float64
	ConsumedBy []string
	Applied    bool
}

type faultPage struct {
	Response  faultResponse
	Outpoints []string
}

type faultView struct {
	Lookup []faultResponse
	Pages  []faultPage
	Stored []faultStored
	Events []faultEvent
}

func (n *faultNode) view(queries []faultQuery, watches []faultWatch, gaspTopics ...string) faultView {
	n.t.Helper()
	var view faultView
	for _, query := range queries {
		for _, route := range []string{"/lookup", "/overlay/query"} {
			view.Lookup = append(view.Lookup, n.lookup(route, query))
		}
	}
	for _, watched := range watches {
		view.Stored = append(view.Stored, n.stored(watched.topic, watched.point))
	}
	for _, topic := range gaspTopics {
		result := faultRequest(n.t, n.handler, "/requestSyncResponse", []byte(`{"version":1,"since":0}`), []string{topic})
		page := faultPage{Response: result}
		if result.Status == http.StatusOK {
			var response gasp.InitialResponse
			require.NoError(n.t, json.Unmarshal(result.Body, &response))
			for _, out := range response.UTXOList {
				page.Outpoints = append(page.Outpoints, out.OutpointString())
			}
		}
		view.Pages = append(view.Pages, page)
	}
	if n.net != nil {
		view.Events = n.net.eventsSince(0)
	}
	return view
}

func (n *faultNode) stored(topic string, point transaction.Outpoint) faultStored {
	n.t.Helper()
	return faultReadStored(n.t, n.rt.v3Eng.Storage, topic, point)
}

func faultReadStored(t *testing.T, store engine.Storage, topic string, point transaction.Outpoint) faultStored {
	t.Helper()
	ctx := t.Context()
	out, err := store.FindOutput(ctx, &point, &topic, nil, false)
	if !errors.Is(err, engine.ErrNotFound) {
		require.NoError(t, err)
	}
	applied, err := store.DoesAppliedTransactionExist(ctx, &overlay.AppliedTransaction{Txid: &point.Txid, Topic: topic})
	require.NoError(t, err)
	view := faultStored{Topic: topic, Outpoint: point.String(), Found: out != nil, Applied: applied}
	if out != nil {
		view.Spent = out.Spent
		view.Score = out.Score
		for _, consumer := range out.ConsumedBy {
			view.ConsumedBy = append(view.ConsumedBy, consumer.String())
		}
	}
	return view
}

func (view faultView) durableDigest(t *testing.T) [32]byte {
	t.Helper()
	view.Events = nil
	return view.digest(t)
}

func (view faultView) digest(t *testing.T) [32]byte {
	t.Helper()
	body, err := json.Marshal(view)
	require.NoError(t, err)
	return sha256.Sum256(body)
}

func faultLookupCount(t *testing.T, response faultResponse) int {
	t.Helper()
	var body struct{ Outputs []json.RawMessage }
	require.NoError(t, json.Unmarshal(response.Body, &body))
	return len(body.Outputs)
}

func TestFaultHarnessLookupReadiness(t *testing.T) {
	for _, tc := range []struct{ header, before, after string }{
		{gaspstatus.TopicSyncDoneHeader, "false", "true"},
		{"X-Overlay-Gasp-Enabled", "false", "true"},
		{"X-Overlay-Gasp-Initial-Sync-Done", "false", "true"},
		{"X-Overlay-Gasp-Interval-Secs", "60", "120"},
		{"X-Overlay-Gasp-Last-Sync-Unix", "1700000000", "1700000001"},
	} {
		t.Run(tc.header, func(t *testing.T) {
			capture := func(value string) faultView {
				node := faultNode{t: t, handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set(tc.header, value)
					_, _ = io.WriteString(w, `{"outputs":[]}`)
				})}
				return node.view([]faultQuery{{"ls_neutral", json.RawMessage(`{}`)}}, nil)
			}
			before, after := capture(tc.before), capture(tc.after)
			require.Len(t, before.Lookup, 2)
			require.Len(t, after.Lookup, 2)
			for i, response := range before.Lookup {
				require.Equal(t, http.StatusOK, response.Status)
				changed := after.Lookup[i]
				require.Equal(t, http.StatusOK, changed.Status)
				require.Equal(t, response.Body, changed.Body)
				require.NotEqual(t, (faultView{Lookup: []faultResponse{response}}).durableDigest(t),
					(faultView{Lookup: []faultResponse{changed}}).durableDigest(t))
			}
		})
	}
}

func TestFaultHarnessExactJSONNumbers(t *testing.T) {
	capture := func(body string) faultView {
		response := faultRequest(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, body)
		}), "/lookup", nil, nil)
		return faultView{Lookup: []faultResponse{response}}
	}
	before := capture(`{"counter":9007199254740992}`)
	after := capture(`{"counter":9007199254740993}`)
	require.NotEqual(t, before.durableDigest(t), after.durableDigest(t))
}
