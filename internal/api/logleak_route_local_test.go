package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/mempool"
	"github.com/BSVanon/Anvil/internal/testlog"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/stretchr/testify/require"
)

type logLeakTipRangeStore struct {
	headerStore
	calls int
}

func (s *logLeakTipRangeStore) RangeHeaders(from, count uint32) ([][]byte, uint32, error) {
	s.calls++
	return s.headerStore.RangeHeaders(from, count)
}

func TestLogLeakGT6HeadersRangeExceedsTip(t *testing.T) {
	for _, mode := range []string{"direct", "inner"} {
		t.Run(mode, func(t *testing.T) {
			id := "GT-6/GET /headers/range/range exceeds tip"
			if mode == "inner" {
				id += "/inner"
			}
			s := testlog.For(id)
			capture := testlog.Start(t)
			srv := testServer(t)
			defer srv.Close()
			store := &logLeakTipRangeStore{headerStore: srv.headerStore}
			srv.headerStore = store
			const from, count = 1234567, 47
			s.RegisterExact("range from", fmt.Sprint(from))
			s.RegisterExact("range count", fmt.Sprint(count))
			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet,
				fmt.Sprintf("/headers/range?from=%d&count=%d&probe=%s", from, count, s.Query), nil)
			setLogLeakHeaders(req, s)
			w := httptest.NewRecorder()
			auditLogLeakRequest(t, req, &s)
			if mode == "inner" {
				logLeakOHTTP(t, srv, srv.Handler(), req, w)
			} else {
				srv.Handler().ServeHTTP(w, req)
			}
			require.Equal(t, 1, store.calls)
			body, echoes := logLeakRangeEchoes(t, w.Body.Bytes(), from, count)
			found := append(s.InOutput(capture.Finish()), s.InHeaders(w.Result().Header)...)
			found = append(append(found, s.Find("body", string(body))...), echoes...)
			logLeakPublicError(400, "range exceeds local tip").withHeaders(privateCORSHeaders.header(mode == "inner")).check(t, w.Code, w.Result().Header, string(body), s)
			checkLogLeak(t, id, found)
		})
	}
}

// Count each echo as it appears on the wire, before checking uniqueness
// and comparing the remaining error contract.
func logLeakRangeEchoes(t *testing.T, body []byte, from, count int) ([]byte, []testlog.Finding) {
	t.Helper()
	d := json.NewDecoder(bytes.NewReader(body))
	open, err := d.Token()
	require.NoError(t, err)
	require.Equal(t, json.Delim('{'), open)
	fields := make(map[string]json.RawMessage)
	var echoes []testlog.Finding
	tipHeightSeen := false
	for d.More() {
		key, err := d.Token()
		require.NoError(t, err)
		name := key.(string)
		var value json.RawMessage
		require.NoError(t, d.Decode(&value))
		switch name {
		case "from":
			require.Equal(t, fmt.Sprint(from), string(value))
			echoes = append(echoes, testlog.Finding{Surface: "body", Kind: name})
		case "count":
			require.Equal(t, fmt.Sprint(count), string(value))
			echoes = append(echoes, testlog.Finding{Surface: "body", Kind: name})
		case "tipHeight":
			require.False(t, tipHeightSeen, "duplicate tipHeight")
			tipHeightSeen = true
			require.Equal(t, "0", string(value)) // The store holds only genesis.
		default:
			fields[name] = value
		}
	}
	require.True(t, tipHeightSeen, "missing tipHeight")
	result, err := json.Marshal(fields)
	require.NoError(t, err)
	return result, echoes
}

func TestLogLeakMempoolWatchAddresses(t *testing.T) {
	for _, mode := range []string{"direct", "inner"} {
		t.Run(mode, func(t *testing.T) {
			id := "GT-5/POST /mempool/watch/" + mode
			s := testlog.For(id)
			capture := testlog.Start(t)
			srv := testServer(t)
			defer srv.Close()
			srv.watcher = mempool.NewWatcher(nil, nil)
			key, _, _ := newKeyWallet(t)
			address, err := script.NewAddressFromPublicKey(key.PubKey(), true)
			require.NoError(t, err)
			s.Address = address.AddressString
			const pattern = "POST /mempool/watch"
			path, body := logLeakRoutes[pattern].request(http.MethodPost, pattern, s)
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, path, strings.NewReader(body))
			setLogLeakHeaders(req, s)
			srv.authToken = s.Form
			req.Header.Set("Authorization", "Bearer "+s.Form)
			w := httptest.NewRecorder()
			auditLogLeakRequest(t, req, &s)
			if mode == "inner" {
				logLeakOHTTP(t, srv, srv.Handler(), req, w)
			} else {
				srv.Handler().ServeHTTP(w, req)
			}
			require.Equal(t, http.StatusOK, w.Code)
			requireLogLeakJSONEq(t, `{"added":1,"failed":0,"errors":null,"watching":1}`, w.Body.String())
			require.Equal(t, []string{s.Address}, srv.watcher.List())
			checkLogLeak(t, id, logLeakAnswerFindings(t, s, capture, w, nil))
		})
	}
}

type logLeakRedirectSource struct {
	redirectContentSource
	visits int
}

func (s *logLeakRedirectSource) FetchRawTx(txid string) (string, error) {
	s.visits++
	return s.redirectContentSource.FetchRawTx(txid)
}

func logLeakAppRedirect(t *testing.T, srv *Server, s *testlog.Sentinels, variant string) (logLeakPathCase, *int) {
	mapID, mapHex := goldenTx(goldenOrd("ord-fs/json", `{"index.html":"`+strings.Repeat("a", 64)+`_0"}`))
	origin := mapID + "_0"
	source := &logLeakRedirectSource{redirectContentSource: redirectContentSource{raw: goldenRaw{mapID: mapHex}}}
	srv.siteMapIndexResolver = newRedirectDirectory(source, map[string][]string{origin: {origin}})
	seedRedirectListing(t, srv, s.Path, origin)
	location := "/content/" + origin + ":-1/"
	status := 0 // Use the row's success status.
	if variant == "helper error" {
		source.raw = nil
		source.errors = map[string]error{mapID: errors.New(s.Upstream)}
		location = "/content/" + origin
		status = http.StatusFound // The resolver failure keeps the catalog origin.
	}
	return logLeakPathCase{
		target: "/app/" + s.Path + "?probe=" + s.Query, status: status, calls: 1,
		successHeader: http.Header{"Location": {location}},
		check: func(t *testing.T, w *httptest.ResponseRecorder) {
			require.Equal(t, fmt.Sprintf("<a href=%q>Found</a>.\n\n", location), w.Body.String())
			require.Equal(t, "text/html; charset=utf-8", w.Result().Header.Get("Content-Type"))
		},
	}, &source.visits
}
