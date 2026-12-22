package sidecar

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSidecarLocationCanonicalOrigin(t *testing.T) {
	for _, tc := range []struct {
		name, origin, redirect string
		accepted               bool
	}{
		{"IDNA U-label and A-label", "https://bücher.example", "https://xn--bcher-kva.example", true},
		{"Unicode fold must not alias", "https://σ.example", "https://ς.example", false},
		{"IPv6 and numeric port", "https://[2001:db8::1]", "https://[2001:0DB8:0:0:0:0:0:1]:0443", true},
		{"numeric nondefault port", "http://example.test:8080", "http://example.test:08080", true},
		{"different IPv6 address", "https://[2001:db8::1]", "https://[2001:db8::2]:443", false},
		{"different port", "https://example.test", "https://example.test:8443", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := WithPublicURL(httptest.NewRequest(http.MethodGet, "/svc/test/a", nil), tc.origin)
			require.Equal(t, tc.accepted, validLocation(req, "test", tc.redirect+"/svc/test/b"))
		})
	}
}

func TestSidecarAdditionalNeverForwardHeaders(t *testing.T) {
	for _, header := range []string{"Payment-Signature", "Payment-Required", "Payment-Response",
		"WWW-Authenticate", "Authentication-Info", "X-Accel-Redirect"} {
		for _, field := range []string{"request_headers", "response_headers"} {
			t.Run(header+"/"+field, func(t *testing.T) {
				reg := New(t.TempDir(), nil)
				e := DefaultEntry("test", "http://127.0.0.1:1")
				require.NoError(t, reg.Add(e))
				if field == "request_headers" {
					e.RequestHeaders = []string{strings.ToLower(header)}
				} else {
					e.ResponseHeaders = []string{strings.ToLower(header)}
				}
				require.ErrorIs(t, reg.Set(e), ErrInvalidHeaders)
				reloaded := injectSidecarStateFields(t, reg, map[string]any{field: []string{header}})
				require.NoError(t, reloaded.Load())
				wire, err := json.Marshal(reloaded.OperatorEntries())
				require.NoError(t, err)
				require.Contains(t, string(wire), `"dropped_headers":["`+http.CanonicalHeaderKey(header)+`"]`)

				headers := http.Header{}
				headers.Set(header, "private")
				require.Empty(t, e.ForwardRequestHeaders(headers).Get(header))
				out, ok := e.forwardResponseHeaders(httptest.NewRequest(http.MethodGet, "/svc/test/", nil), headers)
				require.True(t, ok)
				require.Empty(t, out.Get(header))
			})
		}
	}
}

func TestSidecarStreamConfigurationRefusedAtSetAndLoad(t *testing.T) {
	for _, auth := range []string{"brc31", "none"} {
		for _, fields := range []map[string]any{{"websocket": true}, {"stream": "request"}} {
			for feature := range fields {
				t.Run(auth+"/"+feature, func(t *testing.T) {
					dir := t.TempDir()
					reg := New(dir, nil)
					e := DefaultEntry("test", "http://127.0.0.1:1")
					e.Auth = auth
					if auth == "none" {
						e.PriceSats = 1
					}
					require.NoError(t, reg.Add(e))
					require.ErrorContains(t, reg.Set(entryWithFields(t, e, fields)), "ERR_SIDECAR_INVALID_STREAM")
					reload := injectSidecarStateFields(t, reg, fields)
					require.ErrorContains(t, reload.Load(), "ERR_SIDECAR_INVALID_STREAM")
					require.Empty(t, reload.List())
				})
			}
		}
	}
}

func TestSidecarStreamFieldsPersist(t *testing.T) {
	dir := t.TempDir()
	reg := New(dir, nil)
	e := DefaultEntry("test", "http://127.0.0.1:1")
	e.Auth = "none"
	fields := map[string]any{"stream": "response", "websocket": true, "max_stream_secs": 7, "stream_idle_secs": 3, "max_streams": 2}
	require.NoError(t, reg.Add(entryWithFields(t, e, fields)))
	reloaded := New(dir, nil)
	require.NoError(t, reloaded.Load())
	got, ok := reloaded.Get(e.Name)
	require.True(t, ok)
	wire, err := json.Marshal(got)
	require.NoError(t, err)
	for _, expected := range []string{`"stream":"response"`, `"websocket":true`, `"max_stream_secs":7`, `"stream_idle_secs":3`, `"max_streams":2`} {
		require.Contains(t, string(wire), expected)
	}
}

func TestSidecarWebSocketOriginsAreValidated(t *testing.T) {
	tooMany := make([]string, 17)
	for i := range tooMany {
		tooMany[i] = "https://app.example"
	}
	for _, origins := range [][]string{
		tooMany,
		{"https://" + strings.Repeat("a", 512)},
		{"null"},
		{"https://app.example/"},
		{"https://user@app.example"},
		{"https://app.example:0"},
		{"https://app.example:"},
		{"https://app.example,https://other.example"},
		{"wss://app.example"},
	} {
		reg := New(t.TempDir(), nil)
		e := DefaultEntry("test", "http://127.0.0.1:1")
		e.Auth, e.WebSocket = "none", true
		require.NoError(t, reg.Add(e))
		fields := map[string]any{"websocket_origins": origins}
		updated := entryWithFields(t, e, fields)
		require.ErrorIs(t, reg.Set(updated), ErrInvalidStream)
		require.ErrorIs(t, injectSidecarStateFields(t, reg, fields).Load(), ErrInvalidStream)
	}
}

func entryWithFields(t *testing.T, e Entry, fields map[string]any) Entry {
	t.Helper()
	wire, err := json.Marshal(e)
	require.NoError(t, err)
	var row map[string]any
	require.NoError(t, json.Unmarshal(wire, &row))
	for key, value := range fields {
		row[key] = value
	}
	wire, err = json.Marshal(row)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(wire, &e))
	return e
}

func injectSidecarStateFields(t *testing.T, reg *Registry, fields map[string]any) *Registry {
	t.Helper()
	payload := testStatePayload(t, testStateBytes(t, reg))
	var rows []map[string]any
	require.NoError(t, json.Unmarshal(payload.Registry, &rows))
	for key, value := range fields {
		rows[0][key] = value
	}
	var err error
	payload.Registry, err = json.Marshal(rows)
	require.NoError(t, err)
	writeTestStateBytes(t, reg, encodeTestStatePayload(t, payload))
	return New(filepath.Dir(reg.path), nil)
}

func TestSidecarStreamCountPerEntryAndNode(t *testing.T) {
	reg := New(t.TempDir(), nil)
	for _, name := range []string{"a", "b"} {
		e := DefaultEntry(name, "http://127.0.0.1:1")
		e.Auth, e.MaxConcurrent = "none", 128
		e = entryWithFields(t, e, map[string]any{"stream": "response", "max_streams": 32})
		require.NoError(t, reg.Add(e))
		reg.services[name].status.Healthy = true
	}
	// The third entry can only hit the node limit.
	e := DefaultEntry("c", "http://127.0.0.1:1")
	e.Auth = "none"
	require.NoError(t, reg.Add(entryWithFields(t, e, map[string]any{"stream": "response"})))
	reg.services["c"].status.Healthy = true

	reserve := func(name string) (*Reservation, *Failure) {
		entry, _ := reg.Get(name)
		return reg.Reserve(httptest.NewRequest(http.MethodGet, "/svc/"+name+"/", nil), entry)
	}
	var slots []*Reservation
	var names []string
	defer func() {
		for i, slot := range slots {
			reg.streams.release(names[i])
			slot.Release()
		}
	}()
	for _, name := range []string{"a", "b"} {
		for range 32 {
			slot, failure := reserve(name)
			require.Nil(t, failure)
			slots = append(slots, slot)
			entry, _ := reg.Get(name)
			reg.streams.acquire(entry)
			names = append(names, name)
		}
		_, failure := reserve(name)
		require.NotNil(t, failure)
		require.Equal(t, "ERR_SIDECAR_BUSY", failure.Code)
	}
	_, failure := reserve("c")
	require.NotNil(t, failure)
	require.Equal(t, "ERR_SIDECAR_BUSY", failure.Code)
	reg.streams.release(names[0])
	slots[0].Release()
	slots = slots[1:]
	names = names[1:]
	reused, failure := reserve("c")
	require.Nil(t, failure)
	reused.Release()
}
