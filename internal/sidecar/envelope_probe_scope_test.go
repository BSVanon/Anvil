package sidecar

import (
	"fmt"
	"net/http"
	"os"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
)

// Item 1 (review N1): a health probe that fails for good while decisions
// work owes nothing, however many probe cycles pass.
func TestEnvelopePermanentlyFailingProbeWithWorkingDecisionsOwesNothing(t *testing.T) {
	reg, entry := decisionRegistry(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			http.NotFound(w, r) // a health_path that answers 404
			return
		}
		_, _ = w.Write([]byte(`{"admit":true}`))
	})
	entry, _ = reg.Get(entry.Name)
	entry.EnvelopeTopics = []string{appTopic}
	require.NoError(t, reg.Set(entry))
	recovered := recoveries(t, reg)
	for range 5 {
		probeService(t, reg, entry.Name)
		expectRecovery(t, recovered, false)
	}
	require.NoError(t, reg.AdmitEnvelope(t.Context(), appTopic, envelopeBody("E")))
	expectRecovery(t, recovered, false)
	for range 2 {
		probeService(t, reg, entry.Name)
		require.NoError(t, reg.AdmitEnvelope(t.Context(), appTopic, envelopeBody("E")))
		expectRecovery(t, recovered, false)
	}
	require.Zero(t, owedTopics(reg))
}

// Item 1: an envelope that got an error status once, long before a probe
// that fails for good, is not an outage either: the later answered decision
// forgets it, and a probe failing afterwards owes nothing.
func TestEnvelopeStaleRefusalDoesNotMakeFailingProbeOweRecovery(t *testing.T) {
	var fail atomic.Bool
	fail.Store(true)
	reg, entry := decisionRegistry(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet:
			http.NotFound(w, r)
		case fail.Load():
			http.Error(w, "boom", http.StatusInternalServerError)
		default:
			_, _ = w.Write([]byte(`{"admit":true}`))
		}
	})
	entry, _ = reg.Get(entry.Name)
	entry.EnvelopeTopics = []string{appTopic}
	require.NoError(t, reg.Set(entry))
	recovered := recoveries(t, reg)
	require.ErrorIs(t, reg.AdmitEnvelope(t.Context(), appTopic, envelopeBody("E")), ErrFilterUnavailable)
	fail.Store(false)
	require.NoError(t, reg.AdmitEnvelope(t.Context(), appTopic, envelopeBody("E")))
	for range 5 {
		probeService(t, reg, entry.Name)
		expectRecovery(t, recovered, false)
		require.NoError(t, reg.AdmitEnvelope(t.Context(), appTopic, envelopeBody("E")))
		expectRecovery(t, recovered, false)
	}
}

// Item 1: a real outage, refusals while the probe fails and then an answered
// decision, gives exactly one recovery, however many probes fail.
func TestEnvelopeOutageRecoversExactlyOnceOnAnsweredDecision(t *testing.T) {
	var down atomic.Bool
	down.Store(true)
	reg, entry := decisionRegistry(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case down.Load():
			http.Error(w, "down", http.StatusServiceUnavailable)
		case r.Method == http.MethodGet:
			http.NotFound(w, r) // the probe stays failing after the outage
		default:
			_, _ = w.Write([]byte(`{"admit":true}`))
		}
	})
	entry, _ = reg.Get(entry.Name)
	entry.EnvelopeTopics = []string{appTopic}
	require.NoError(t, reg.Set(entry))
	recovered := recoveries(t, reg)
	require.ErrorIs(t, reg.AdmitEnvelope(t.Context(), appTopic, envelopeBody("E")), ErrFilterUnavailable)
	for range 3 {
		probeService(t, reg, entry.Name)
		expectRecovery(t, recovered, false) // still down
	}
	down.Store(false)
	require.NoError(t, reg.AdmitEnvelope(t.Context(), appTopic, envelopeBody("E")))
	expectRecovery(t, recovered, true)
	for range 3 {
		probeService(t, reg, entry.Name)
		require.NoError(t, reg.AdmitEnvelope(t.Context(), appTopic, envelopeBody("E")))
		expectRecovery(t, recovered, false) // exactly one
	}
}

// Item 2 (review N2): while every data topic is held, any valid topic name
// from a peer can be refused, but the owed topics stay within the bound, and
// a topic owed before the flood is still recovered after the repair.
func TestEnvelopeOwedTopicsStayBoundedWhileEveryTopicHeld(t *testing.T) {
	saved := saveBoundState(t)
	require.NoError(t, os.WriteFile(saved.marker, []byte{'{', 0xff}, 0600))
	require.NoError(t, os.WriteFile(saved.state, []byte{0xff}, 0600))
	running := New(saved.dir, nil)
	running.SetBindingCatalog(saved.catalog)
	require.Error(t, running.Load())
	require.True(t, running.HeldEnvelopeTopics().All)
	recovered := recoveries(t, running)
	require.ErrorIs(t, running.AdmitEnvelope(t.Context(), appTopic, envelopeBody("held")), ErrFilterUnavailable)
	for i := range 4 * maxHeldAllOwedTopics {
		topic := fmt.Sprintf("app:flood-%d", i)
		require.ErrorIs(t, running.AdmitEnvelope(t.Context(), topic, envelopeBody("x")), ErrFilterUnavailable)
		require.LessOrEqual(t, owedTopics(running), maxHeldAllOwedTopics)
	}
	require.Equal(t, maxHeldAllOwedTopics, owedTopics(running))

	saved.repair(t)
	require.NoError(t, running.Load())
	probeService(t, running, "filter")
	expectRecovery(t, recovered, true)
	require.NoError(t, running.AdmitEnvelope(t.Context(), appTopic, envelopeBody("held")))
	require.Zero(t, owedTopics(running), "topics the repaired state does not bind are dropped")
}
