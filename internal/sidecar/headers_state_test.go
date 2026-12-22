package sidecar

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSidecarHeaderValidationOnStateLoad(t *testing.T) {
	for _, tc := range []struct {
		name, field string
		values      []string
	}{
		{"blocked name", "request_headers", []string{"Proxy-Anything"}},
		{"name bytes", "response_headers", []string{strings.Repeat("x", 1025)}},
		{"challenge request", "request_headers", []string{"X402-Challenge"}},
		{"challenge response", "response_headers", []string{"x402-CHALLENGE"}},
		{"refresh request", "request_headers", []string{"Refresh"}},
		{"refresh response", "response_headers", []string{"rEfReSh"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			reg := New(dir, nil)
			require.NoError(t, reg.Add(DefaultEntry("sample", "http://127.0.0.1:1")))
			payload := testStatePayload(t, testStateBytes(t, reg))
			var rows []map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(payload.Registry, &rows))
			names, err := json.Marshal(tc.values)
			require.NoError(t, err)
			rows[0][tc.field] = names
			payload.Registry, err = json.Marshal(rows)
			require.NoError(t, err)
			writeTestStateBytes(t, reg, encodeTestStatePayload(t, payload))
			reload := New(dir, nil)
			require.ErrorContains(t, reload.Load(), "ERR_SIDECAR_INVALID_HEADERS")
			require.Equal(t, StateDamaged, reload.StateCode())
			require.Empty(t, reload.List())
		})
	}
}
