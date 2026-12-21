package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/v3engine"
	"github.com/BSVanon/Anvil/internal/sidecar"
	"github.com/BSVanon/Anvil/internal/txrelay"
	"github.com/stretchr/testify/require"
)

func TestSidecarRefusalPrecedesNetworkAcceptanceBroadcast(t *testing.T) {
	var ready atomic.Bool
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var decision struct{ Topic string }
		if err := json.NewDecoder(r.Body).Decode(&decision); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if decision.Topic == "tm_bound" && !ready.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte(`{"admit":[0]}`))
	}))
	defer upstream.Close()
	reg := sidecar.New(t.TempDir(), nil)
	reg.SetBindingCatalog(sidecar.BindingCatalog{AdmissionTopics: map[string]bool{"tm_first": true, "tm_bound": true}})
	entry := sidecar.DefaultEntry("decision", upstream.URL)
	entry.AdmissionTopics = []string{"tm_first", "tm_bound"}
	require.NoError(t, reg.Add(entry))
	body, tx := declaredKnobBEEF(t, 1)

	arc := &declaredKnobARC{}
	arc.reset(tx.TxID().String(), "SEEN_ON_NETWORK", "")
	network := httptest.NewServer(arc)
	defer network.Close()
	topics := map[string][]byte{
		"tm_first": declaredKnobJSON("tm_first", "all_outputs", "network_accepted"),
		"tm_other": declaredKnobJSON("tm_other", "all_outputs", "network_accepted"),
		"tm_bound": declaredKnobJSON("tm_bound", "all_outputs", ""),
	}
	h, _, _, _ := newDeclaredKnobEngineWithConfig(t, topics, txrelay.NewARCClient(network.URL, ""), false, func(c *v3engine.Config) { c.Sidecars = reg })

	const requested = `["tm_other","tm_first","tm_bound"]`
	failed := submitDecision(h, body, requested)
	require.Equalf(t, http.StatusServiceUnavailable, failed.Code, "%s", failed.Body.String())
	require.Contains(t, failed.Body.String(), sidecar.FilterUnavailableCode)
	posts, _, _ := arc.calls()
	require.Zero(t, posts, "a network acceptance check propagated the rejected submit")

	ready.Store(true)
	accepted := submitDecision(h, body, requested)
	require.Equalf(t, http.StatusOK, accepted.Code, "%s", accepted.Body.String())
	posts, _, _ = arc.calls()
	require.Equal(t, 1, posts, "the original shared acceptance check still applies")
}
