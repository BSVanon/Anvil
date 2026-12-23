package sidecar

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// knobCases names every optional entry limit with its bounds and field.
var knobCases = []struct {
	name     string
	low, max int
	set      func(*Entry, int)
}{
	{"control_rate", minControlRate, maxControlRate, func(e *Entry, v int) { e.ControlRate = v }},
	{"control_burst", minControlBurst, maxControlBurst, func(e *Entry, v int) { e.ControlBurst = v }},
	{"decision_timeout_ms", minDecisionMillis, maxDecisionMillis, func(e *Entry, v int) { e.DecisionTimeoutMillis = v }},
	{"health_interval_secs", minHealthInterval, maxHealthInterval, func(e *Entry, v int) { e.HealthIntervalSecs = v }},
	{"health_timeout_secs", minHealthTimeout, maxHealthTimeout, func(e *Entry, v int) {
		e.HealthTimeoutSecs, e.HealthIntervalSecs = v, maxHealthInterval
	}},
	{"lookup_request_bytes", minLookupRequest, maxLookupRequest, func(e *Entry, v int) { e.LookupRequestBytes = v }},
	{"lookup_response_bytes", minLookupResponse, maxLookupResponse, func(e *Entry, v int) { e.LookupResponseBytes = v }},
	{"lookup_max_outpoints", minLookupOutpoints, maxLookupOutpoints, func(e *Entry, v int) { e.LookupMaxOutpoints = v }},
	{"client_rate_per_min", minClientRatePerMin, maxClientRate, func(e *Entry, v int) { e.ClientRatePerMin = v }},
	{"client_burst", minClientBurst, maxClientBurst, func(e *Entry, v int) { e.ClientRatePerMin, e.ClientBurst = 60, v }},
}

// With no new field set, every limit is today's constant and the stored
// entry carries none of the new keys, so its bytes and revision are unchanged.
func TestKnobDefaultsEqualTodaysConstantsAndSerializeAbsent(t *testing.T) {
	e := DefaultEntry("x", "http://127.0.0.1:1")
	require.Equal(t, 50, e.controlRate())
	require.Equal(t, 100, e.controlBurst())
	require.Equal(t, 3*time.Second, e.decisionDeadline())
	require.Equal(t, 15*time.Second, e.healthInterval())
	require.Equal(t, 3*time.Second, e.healthTimeout())
	require.Equal(t, 64<<10, e.lookupRequestLimit())
	require.Equal(t, 256<<10, e.lookupResponseLimit())
	require.Equal(t, 1000, e.lookupOutpointLimit())
	require.False(t, e.ClientLimited(), "forwards are unlimited per client by default")
	require.NoError(t, e.validate())
	raw, err := json.Marshal(toRegistryEntry(e))
	require.NoError(t, err)
	for _, knob := range knobCases {
		require.NotContains(t, string(raw), knob.name)
	}
}

// Each knob is bounded where an entry is added, replaced or loaded: the edges
// are accepted, one past either edge is refused, and a negative is refused.
func TestKnobBoundsAtLoad(t *testing.T) {
	for _, knob := range knobCases {
		t.Run(knob.name, func(t *testing.T) {
			for _, ok := range []int{0, knob.low, knob.max} {
				e := DefaultEntry("x", "http://127.0.0.1:1")
				knob.set(&e, ok)
				require.NoError(t, e.validate(), "%s=%d", knob.name, ok)
			}
			for _, bad := range []int{-1, knob.low - 1, knob.max + 1} {
				if bad == 0 {
					continue
				}
				e := DefaultEntry("x", "http://127.0.0.1:1")
				knob.set(&e, bad)
				require.Error(t, e.validate(), "%s=%d", knob.name, bad)
			}
		})
	}
	t.Run("through the registry", func(t *testing.T) {
		reg := New(t.TempDir(), nil)
		e := DefaultEntry("x", "http://127.0.0.1:1")
		e.DecisionTimeoutMillis = maxDecisionMillis + 1
		require.Error(t, reg.Add(e))
		e.DecisionTimeoutMillis = 500
		require.NoError(t, reg.Add(e))
		stored, _ := reg.Get("x")
		require.Equal(t, 500, stored.DecisionTimeoutMillis)
		// A hand-edited state file with an out-of-range value is refused on load.
		loaded := New(filepath.Dir(reg.path), nil)
		bad := stored
		bad.DecisionTimeoutMillis = 1
		writeTestStateEntries(t, reg, bad)
		require.Error(t, loaded.Load())
	})
	t.Run("health timeout cannot exceed its interval", func(t *testing.T) {
		e := DefaultEntry("x", "http://127.0.0.1:1")
		e.HealthTimeoutSecs, e.HealthIntervalSecs = 10, 5
		require.Error(t, e.validate())
		e.HealthTimeoutSecs, e.HealthIntervalSecs = 20, 0 // the default interval is 15
		require.Error(t, e.validate())
		e = DefaultEntry("x", "http://127.0.0.1:1")
		e.HealthIntervalSecs = 1 // an unset timeout shrinks to the interval
		require.NoError(t, e.validate())
		require.Equal(t, time.Second, e.healthTimeout())
	})
	t.Run("client burst needs a client rate", func(t *testing.T) {
		e := DefaultEntry("x", "http://127.0.0.1:1")
		e.ClientBurst = 5
		require.Error(t, e.validate())
	})
	t.Run("unknown and null fields stay refused", func(t *testing.T) {
		var e Entry
		require.Error(t, json.Unmarshal([]byte(`{"name":"x","upstream":"http://127.0.0.1:1","control_rate":null}`), &e))
		require.NoError(t, json.Unmarshal([]byte(`{"name":"x","upstream":"http://127.0.0.1:1","control_rate":7}`), &e))
		require.Equal(t, 7, e.ControlRate)
	})
}

// control_rate and control_burst set the entry's control-call bucket.
func TestKnobControlRateAndBurstTakeEffect(t *testing.T) {
	for _, tc := range []struct {
		name   string
		burst  int
		denied int // the call number that gets 429, 0 for none in six calls
	}{{"burst 2", 2, 3}, {"default burst", 0, 0}} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			r := New(dir, nil)
			c := r.EnableControl(dir, ":65535")
			t.Cleanup(c.Close)
			entry := DefaultEntry("caller", "http://127.0.0.1:1")
			entry.Scopes = []string{ScopePublish}
			entry.ControlRate, entry.ControlBurst = 1, tc.burst
			require.NoError(t, r.Add(entry))
			secret, _ := r.secrets.Secret(entry.Name)
			c.SetScopedRoutes(func(*http.Request) ScopedRoute {
				return ScopedRoute{Pattern: "GET /test", Scope: ScopePublish, Serve: func(w http.ResponseWriter, _ *http.Request, _ ScopedGrant) {
					w.WriteHeader(http.StatusNoContent)
				}}
			})
			denied := 0
			for call := uint64(1); call <= 6; call++ {
				rec := httptest.NewRecorder()
				c.serveScoped(rec, scopedTestRequest("http://localhost/test", entry.Name, secret, call, nil))
				if rec.Code == http.StatusTooManyRequests && denied == 0 {
					denied = int(call)
				}
			}
			require.Equal(t, tc.denied, denied)
		})
	}
}

func knobDecisionRegistry(t *testing.T, handler http.HandlerFunc, mutate func(*Entry)) *Registry {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	reg := New(t.TempDir(), nil)
	reg.SetBindingCatalog(BindingCatalog{LookupServices: map[string]bool{"ls_example": true}})
	entry := DefaultEntry("filter", server.URL)
	entry.LookupServices = []string{"ls_example"}
	mutate(&entry)
	require.NoError(t, reg.Add(entry))
	return reg
}

// decision_timeout_ms ends a slow decision at its own limit, not the 3 s one.
func TestKnobDecisionTimeoutTakesEffect(t *testing.T) {
	slow := func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(700 * time.Millisecond):
			_, _ = io.WriteString(w, `{"outpoints":[]}`)
		case <-r.Context().Done():
		}
	}
	short := knobDecisionRegistry(t, slow, func(e *Entry) { e.DecisionTimeoutMillis = 150 })
	start := time.Now()
	_, _, err := short.LookupDecision(t.Context(), "ls_example", json.RawMessage(`{}`))
	require.ErrorIs(t, err, ErrLookupUnavailable)
	require.Less(t, time.Since(start), 600*time.Millisecond)
	long := knobDecisionRegistry(t, slow, func(*Entry) {})
	_, _, err = long.LookupDecision(t.Context(), "ls_example", json.RawMessage(`{}`))
	require.NoError(t, err, "the default 3 s limit lets the same answer through")
}

// The three lookup limits each refuse at their own bound and nothing else.
func TestKnobLookupCapsTakeEffect(t *testing.T) {
	reply := func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"outpoints":["`+strings.Repeat("a", 64)+`.0","`+strings.Repeat("b", 64)+`.0","`+strings.Repeat("c", 64)+`.0"]}`)
	}
	query := json.RawMessage(`{}`)
	for _, tc := range []struct {
		name   string
		mutate func(*Entry)
		query  json.RawMessage
	}{
		{"lookup_max_outpoints", func(e *Entry) { e.LookupMaxOutpoints = 2 }, query},
		{"lookup_response_bytes", func(e *Entry) { e.LookupResponseBytes = minLookupResponse }, query},
		{"lookup_request_bytes", func(e *Entry) { e.LookupRequestBytes = minLookupRequest }, json.RawMessage(`"` + strings.Repeat("x", minLookupRequest) + `"`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			handler := reply
			if tc.name == "lookup_response_bytes" {
				handler = func(w http.ResponseWriter, r *http.Request) {
					_, _ = io.WriteString(w, `{"outpoints":[]}`+strings.Repeat(" ", minLookupResponse))
				}
			}
			tight := knobDecisionRegistry(t, handler, tc.mutate)
			_, _, err := tight.LookupDecision(t.Context(), "ls_example", tc.query)
			require.ErrorIs(t, err, ErrLookupUnavailable)
			// The same answer passes under the built-in limits (3 outpoints
			// under 1000; a 1 KiB request under 64 KiB).
			loose := knobDecisionRegistry(t, handler, func(*Entry) {})
			_, _, err = loose.LookupDecision(t.Context(), "ls_example", tc.query)
			require.NoError(t, err)
		})
	}
}

// health_timeout_secs cuts a slow probe at its own limit.
func TestKnobHealthTimeoutTakesEffect(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(1500 * time.Millisecond):
		case <-r.Context().Done():
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(upstream.Close)
	reg := New(t.TempDir(), nil)
	entry := DefaultEntry("x", upstream.URL)
	require.Equal(t, "", reg.checkHealth(t.Context(), entry), "the default 3 s limit passes a 1.5 s answer")
	entry.HealthTimeoutSecs = 1
	require.Equal(t, "health request timed out", reg.checkHealth(t.Context(), entry))
}

// health_interval_secs sets the probe cadence.
func TestKnobHealthIntervalTakesEffect(t *testing.T) {
	var probes atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		probes.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(upstream.Close)
	reg := New(t.TempDir(), nil)
	entry := DefaultEntry("x", upstream.URL)
	entry.HealthIntervalSecs = 1
	require.NoError(t, reg.Add(entry))
	runCtx, stop := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		reg.Run(runCtx)
	}()
	require.Eventually(t, func() bool { return probes.Load() >= 3 }, 4*time.Second, 20*time.Millisecond,
		"a 1 s interval probes at least three times in 4 s; the 15 s default would probe once")
	stop()
	<-done
}
