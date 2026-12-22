package sidecar

import (
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func owedTopics(reg *Registry) int {
	reg.envelopeOutages.mu.Lock()
	defer reg.envelopeOutages.mu.Unlock()
	return len(reg.envelopeOutages.owed)
}

// Item 1 (review N1): one envelope that gets an HTTP error status, or no
// answer within the deadline, while probes pass is refused retryably and
// owes nothing, so no probe cycle ever recovers the topic.
func TestEnvelopeRequestFailureWithPassingProbesOwesNothing(t *testing.T) {
	for _, failure := range []string{"HTTP 500", "deadline exceeded"} {
		t.Run(failure, func(t *testing.T) {
			reg, entry := decisionRegistry(t, func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodGet:
					w.WriteHeader(http.StatusOK)
				case envelopePayload(r) != "E":
					_, _ = w.Write([]byte(`{"admit":true}`))
				case failure == "HTTP 500":
					http.Error(w, "boom", http.StatusInternalServerError)
				default:
					select {
					case <-r.Context().Done():
					case <-time.After(decisionTimeout + 2*time.Second):
					}
				}
			})
			entry, _ = reg.Get(entry.Name)
			entry.EnvelopeTopics = []string{appTopic}
			require.NoError(t, reg.Set(entry))
			recovered := recoveries(t, reg)
			require.ErrorIs(t, reg.AdmitEnvelope(t.Context(), appTopic, envelopeBody("E")), ErrFilterUnavailable)
			require.Zero(t, owedTopics(reg), "a request-specific failure is not outage evidence")
			for range 5 { // probe cycles, with E refused again each time, as a peer's catch-up would
				probeService(t, reg, entry.Name)
				expectRecovery(t, recovered, false)
				if failure == "HTTP 500" {
					require.ErrorIs(t, reg.AdmitEnvelope(t.Context(), appTopic, envelopeBody("E")), ErrFilterUnavailable)
				}
			}
			require.Zero(t, owedTopics(reg))
		})
	}
}

// Item 1: a real outage, the probe failing and then passing, recovers the
// topic once, even when the envelope that was refused met only an HTTP error.
func TestEnvelopeProbeOutageRecoversOnce(t *testing.T) {
	var down atomic.Bool
	reg, entry := decisionRegistry(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case down.Load():
			http.Error(w, "down", http.StatusServiceUnavailable)
		case r.Method == http.MethodGet:
			w.WriteHeader(http.StatusOK)
		default:
			_, _ = w.Write([]byte(`{"admit":true}`))
		}
	})
	entry, _ = reg.Get(entry.Name)
	entry.EnvelopeTopics = []string{appTopic}
	require.NoError(t, reg.Set(entry))
	recovered := recoveries(t, reg)
	probeService(t, reg, entry.Name)
	expectRecovery(t, recovered, false)

	down.Store(true)
	require.ErrorIs(t, reg.AdmitEnvelope(t.Context(), appTopic, envelopeBody("E")), ErrFilterUnavailable)
	probeService(t, reg, entry.Name)
	expectRecovery(t, recovered, false) // still down
	down.Store(false)
	probeService(t, reg, entry.Name)
	expectRecovery(t, recovered, true)
	probeService(t, reg, entry.Name)
	expectRecovery(t, recovered, false) // once
}

// savedState holds a data dir whose saved state binds appTopic, with the
// state and marker bytes to restore after a test damages them.
type savedState struct {
	dir, state, marker string
	stateData          []byte
	markerData         []byte
	catalog            BindingCatalog
}

func saveBoundState(t *testing.T) savedState {
	t.Helper()
	var asked atomic.Int32
	dir, catalog := boundStateDir(t, true, &asked)
	saved := savedState{dir: dir, catalog: catalog, state: filepath.Join(dir, stateFileName)}
	saved.marker = markerPath(saved.state)
	var err error
	saved.stateData, err = os.ReadFile(saved.state)
	require.NoError(t, err)
	saved.markerData, err = os.ReadFile(saved.marker)
	require.NoError(t, err)
	return saved
}

func (s savedState) repair(t *testing.T) {
	t.Helper()
	require.NoError(t, os.WriteFile(s.state, s.stateData, 0600))
	require.NoError(t, os.WriteFile(s.marker, s.markerData, 0600))
}

// Item 2 (review N2): an envelope refused while every data topic is held
// owes its topic; once the state is repaired and reloaded on the running
// daemon, the topic's probe passes and the topic is recovered.
func TestEnvelopeRefusedWhileEveryTopicHeldIsRecoveredAfterRepair(t *testing.T) {
	saved := saveBoundState(t)
	require.NoError(t, os.WriteFile(saved.marker, []byte{'{', 0xff}, 0600))
	require.NoError(t, os.WriteFile(saved.state, []byte{0xff}, 0600))
	running := New(saved.dir, nil)
	running.SetBindingCatalog(saved.catalog)
	require.Error(t, running.Load())
	require.True(t, running.HeldEnvelopeTopics().All)
	recovered := recoveries(t, running)
	require.ErrorIs(t, running.AdmitEnvelope(t.Context(), appTopic, envelopeBody("held")), ErrFilterUnavailable)
	require.Equal(t, 1, owedTopics(running), "the refused topic is owed a recovery")

	saved.repair(t)
	require.NoError(t, running.Load())
	require.False(t, running.HeldEnvelopeTopics().All)
	probeService(t, running, "filter")
	expectRecovery(t, recovered, true)
	require.NoError(t, running.AdmitEnvelope(t.Context(), appTopic, envelopeBody("held")), "the envelope is stored once pulled again")
}

// Item 2: a topic held by its recorded binding, with the marker readable,
// is recovered the same way once the state loads again.
func TestEnvelopeRefusedWhileTopicHeldIsRecoveredAfterRepair(t *testing.T) {
	saved := saveBoundState(t)
	require.NoError(t, os.WriteFile(saved.state, []byte{0xff}, 0600))
	running := New(saved.dir, nil)
	running.SetBindingCatalog(saved.catalog)
	require.Error(t, running.Load())
	require.False(t, running.HeldEnvelopeTopics().All)
	require.Equal(t, []string{appTopic}, running.HeldEnvelopeTopics().Topics)
	recovered := recoveries(t, running)
	require.ErrorIs(t, running.AdmitEnvelope(t.Context(), appTopic, envelopeBody("held")), ErrFilterUnavailable)

	saved.repair(t)
	require.NoError(t, running.Load())
	require.Empty(t, running.HeldEnvelopeTopics().Topics)
	probeService(t, running, "filter")
	expectRecovery(t, recovered, true)
	require.NoError(t, running.AdmitEnvelope(t.Context(), appTopic, envelopeBody("held")))
}

// Item 3 (review N3): a saved state that fails validation after a config
// change, with the file intact, holds the recorded envelope topics.
func TestEnvelopeTopicsHeldWhenSavedStateFailsValidation(t *testing.T) {
	var asked atomic.Int32
	dir, _ := boundStateDir(t, true, &asked)
	restarted := New(dir, nil)
	restarted.SetBindingCatalog(BindingCatalog{AdmissionTopics: map[string]bool{"tm_example": true}}) // ls_example removed
	require.Error(t, restarted.Load())
	require.NotEmpty(t, restarted.StateCode())
	data, err := os.ReadFile(filepath.Join(dir, stateFileName))
	require.NoError(t, err)
	require.NotEmpty(t, data, "the state file is intact")
	require.True(t, restarted.EnvelopeTopicBound(appTopic))
	require.ErrorIs(t, restarted.AdmitEnvelope(t.Context(), appTopic, envelopeBody("while held")), ErrFilterUnavailable)
	require.Zero(t, asked.Load(), "a held topic is refused without asking")
	require.Equal(t, HeldEnvelopeTopics{Topics: []string{appTopic}}, restarted.HeldEnvelopeTopics())
	require.False(t, restarted.EnvelopeTopicBound("app:other"))
}
