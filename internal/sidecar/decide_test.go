package sidecar

import (
	"crypto/sha256"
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

	"github.com/stretchr/testify/require"
)

func decisionRegistry(t *testing.T, handler http.HandlerFunc) (*Registry, Entry) {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	reg := New(t.TempDir(), nil)
	reg.SetBindingCatalog(BindingCatalog{
		LookupServices: map[string]bool{"ls_example": true}, AdmissionTopics: map[string]bool{"tm_example": true},
	})
	entry := DefaultEntry("filter", server.URL)
	entry.BasePath = "/decision"
	entry.LookupServices = []string{"ls_example"}
	entry.AdmissionTopics = []string{"tm_example"}
	require.NoError(t, reg.Add(entry))
	return reg, entry
}

func TestDecisionBindingValidationAndReload(t *testing.T) {
	reg, entry := decisionRegistry(t, func(w http.ResponseWriter, r *http.Request) {})
	loaded := New(filepath.Dir(reg.path), nil)
	loaded.SetBindingCatalog(reg.catalog)
	require.NoError(t, loaded.Load())

	duplicate := entry
	duplicate.Name = "second"
	require.ErrorContains(t, loaded.Add(duplicate), "already bound")
	good := testStateBytes(t, reg)
	entry, _ = reg.Get(entry.Name)
	writeTestStateEntries(t, reg, entry, duplicate)
	require.ErrorContains(t, loaded.Load(), "ls_example")
	require.NotNil(t, loaded.binding(admissionBinding, "tm_example"))

	for _, test := range []struct {
		field string
		edit  func(*Entry)
	}{
		{"lookup_services", func(e *Entry) { e.LookupServices = []string{"ls_missing"} }},
		{"admission_topics", func(e *Entry) { e.AdmissionTopics = []string{"tm_missing"} }},
		{"admission_topics", func(e *Entry) { e.AdmissionTopics = []string{"tm_example", "tm_example"} }},
		{"lookup_services", func(e *Entry) { e.LookupServices = []string{"bad"} }},
	} {
		writeTestStateBytes(t, reg, good)
		candidate := entry
		test.edit(&candidate)
		writeTestStateEntries(t, reg, candidate)
		require.ErrorContains(t, loaded.Load(), test.field)
		require.NotNil(t, loaded.binding(lookupBinding, "ls_example"))
	}
	writeTestStateBytes(t, reg, good)
	entry.LookupServices, entry.AdmissionTopics = nil, nil
	writeTestStateEntries(t, reg, entry)
	require.NoError(t, loaded.Load())
	require.Nil(t, loaded.bindings.Load())
}

func TestEnvelopeBindingSetLoadAndDuplicate(t *testing.T) {
	reg, entry := decisionRegistry(t, func(w http.ResponseWriter, r *http.Request) {})
	loaded := New(filepath.Dir(reg.path), nil)
	loaded.SetBindingCatalog(reg.catalog)
	require.NoError(t, loaded.Load(), "load the previous two-slot format")
	path := statePath(reg.path)
	info, err := os.Stat(path)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0600), info.Mode().Perm())

	// Exercise the operator JSON field as well as the locked state write.
	require.NoError(t, json.Unmarshal([]byte(`["example"]`), &entry.EnvelopeTopics))
	require.NoError(t, reg.Set(entry))
	require.NoError(t, loaded.Load())
	persisted, ok := loaded.Get(entry.Name)
	require.True(t, ok)
	require.Equal(t, []string{"example"}, persisted.EnvelopeTopics)
	require.Equal(t, [][]string{{"ls_example"}, {"tm_example"}, {"example"}}, testStatePayload(t, testStateBytes(t, reg)).Bindings)

	other := DefaultEntry("other", entry.Upstream)
	other.EnvelopeTopics = []string{"example"}
	require.ErrorContains(t, loaded.Add(other), "already bound")
	entry.EnvelopeTopics = []string{"mesh:heartbeat"}
	require.EqualError(t, loaded.Set(entry), ReservedEnvelopeTopicMessage)

	// A truncated current policy cannot make a bound topic unfiltered.
	payload := testStatePayload(t, testStateBytes(t, reg))
	payload.Bindings = payload.Bindings[:2]
	writeTestStateBytes(t, reg, encodeTestStatePayload(t, payload))
	restarted := New(filepath.Dir(reg.path), nil)
	restarted.SetBindingCatalog(reg.catalog)
	require.Error(t, restarted.Load())
	require.NotNil(t, restarted.binding(envelopeBinding, "example"))
	require.Nil(t, restarted.binding(envelopeBinding, "example").service)
}

func TestDecisionSigningCapsAndRedirect(t *testing.T) {
	var secret string
	var calls atomic.Int32
	var mode atomic.Int32
	reg, _ := decisionRegistry(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		id := r.Header.Get(HeaderRequestID)
		fields := Fields{Method: r.Method, Path: r.URL.EscapedPath(), RequestID: id,
			Timestamp: time.Now().Unix(), BodySHA256: sha256.Sum256(body)}
		valid := false
		for _, stamp := range []int64{fields.Timestamp, fields.Timestamp - 1} {
			fields.Timestamp = stamp
			valid = valid || Verify(secret, fields, r.Header.Get(HeaderSignature), time.Now(), DefaultMaxSkew)
		}
		if !valid || id == "" || r.Method != http.MethodPost {
			t.Errorf("invalid signed decision request for %s", r.URL.Path)
		}
		switch mode.Load() {
		case 1:
			http.Redirect(w, r, "/unwanted", http.StatusTemporaryRedirect)
		case 2:
			_, _ = io.WriteString(w, `{"outpoints":[]}`+strings.Repeat(" ", lookupResponseCap))
		case 3:
			_, _ = io.WriteString(w, `{"admit":[],"admit":[0]}`)
		case 4:
			_, _ = io.WriteString(w, `{"admit":[0]}`+strings.Repeat(" ", filterResponseCap))
		case 5:
			_ = json.NewEncoder(w).Encode(map[string][]string{"outpoints": make([]string, maxDecisionOutpoints+1)})
		default:
			if r.URL.Path != "/decision/anvil/lookup" || string(body) != `{"service":"ls_example","query":{"pick":1}}` {
				t.Errorf("unexpected request %s %s", r.URL.Path, body)
			}
			_, _ = io.WriteString(w, `{"outpoints":[]}`)
		}
	})
	secret, _ = reg.secrets.Secret("filter")
	query := json.RawMessage(`{"pick":1}`)
	result, bound, err := reg.LookupDecision(t.Context(), "ls_example", query)
	require.NoError(t, err)
	require.True(t, bound)
	require.Empty(t, result)
	for _, failure := range []int32{1, 2, 5} {
		mode.Store(failure)
		_, _, err := reg.LookupDecision(t.Context(), "ls_example", query)
		require.ErrorIs(t, err, ErrLookupUnavailable)
	}
	_, _, err = reg.LookupDecision(t.Context(), "ls_example", json.RawMessage(`"`+strings.Repeat("x", lookupRequestCap)+`"`))
	require.ErrorIs(t, err, ErrLookupUnavailable)
	require.Equal(t, int32(4), calls.Load())
	binding := reg.binding(admissionBinding, "tm_example")
	for _, failure := range []int32{3, 4} {
		mode.Store(failure)
		require.ErrorIs(t, reg.decide(t.Context(), binding, "/anvil/admit", struct{}{}, admissionJSONSize("tm_example", 0, 0), filterResponseCap, "admit", new([]uint32)), ErrFilterUnavailable)
	}
	require.ErrorIs(t, reg.decide(t.Context(), binding, "/anvil/admit", strings.Repeat("x", 64), 64, filterResponseCap, "admit", new([]uint32)), ErrAdmissionRequestTooLarge)
	require.Equal(t, int32(6), calls.Load())
}

func TestDecisionTimeoutIncludesBody(t *testing.T) {
	reg, _ := decisionRegistry(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"outpoints":[`)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	})
	start := time.Now()
	_, bound, err := reg.LookupDecision(t.Context(), "ls_example", json.RawMessage(`{}`))
	require.True(t, bound)
	require.ErrorIs(t, err, ErrLookupUnavailable)
	require.WithinDuration(t, start.Add(decisionTimeout), time.Now(), time.Second)
}
