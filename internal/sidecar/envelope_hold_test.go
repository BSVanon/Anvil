package sidecar

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/BSVanon/Anvil/internal/sitesfile"
	"github.com/stretchr/testify/require"
)

// boundStateDir saves appTopic's envelope binding, plus a lookup and an
// admission binding when withEnvelope is false, and returns the data dir.
func boundStateDir(t *testing.T, withEnvelope bool, asked *atomic.Int32) (string, BindingCatalog) {
	t.Helper()
	reg, entry := decisionRegistry(t, func(w http.ResponseWriter, r *http.Request) {
		asked.Add(1)
		_, _ = w.Write([]byte(`{"admit":true}`))
	})
	if withEnvelope {
		entry, _ = reg.Get(entry.Name)
		entry.EnvelopeTopics = []string{appTopic}
		require.NoError(t, reg.Set(entry))
	}
	return filepath.Dir(reg.path), reg.catalog
}

func damageState(t *testing.T, dir, damage string) {
	t.Helper()
	path := filepath.Join(dir, stateFileName)
	switch damage {
	case "missing":
		require.NoError(t, os.Remove(path))
	case "chmod 0":
		if os.Geteuid() == 0 {
			t.Skip("root reads a mode 0 file")
		}
		require.NoError(t, os.Chmod(path, 0))
	case "one 0xff byte":
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		data[len(data)/2] = 0xff
		require.NoError(t, os.WriteFile(path, data, 0600))
	}
}

// Item 4 (review B3): when the state is missing, unreadable or damaged, the
// envelope topics recorded in the presence marker are held: refused
// retryably without asking any filter, and named by doctor.
func TestEnvelopeTopicsHeldWhenStateFails(t *testing.T) {
	for _, damage := range []string{"missing", "chmod 0", "one 0xff byte"} {
		t.Run(damage, func(t *testing.T) {
			var asked atomic.Int32
			dir, catalog := boundStateDir(t, true, &asked)
			damageState(t, dir, damage)
			restarted := New(dir, nil)
			restarted.SetBindingCatalog(catalog)
			require.Error(t, restarted.Load())
			require.NotEmpty(t, restarted.StateCode())
			require.True(t, restarted.EnvelopeTopicBound(appTopic))
			require.ErrorIs(t, restarted.AdmitEnvelope(t.Context(), appTopic, envelopeBody("held")), ErrFilterUnavailable)
			require.Zero(t, asked.Load(), "a held topic is refused without asking")
			want := HeldEnvelopeTopics{Topics: []string{appTopic}}
			require.Equal(t, want, restarted.HeldEnvelopeTopics())
			require.Equal(t, want, OfflineHeldEnvelopeTopics(dir))
			require.False(t, restarted.EnvelopeTopicBound("app:other"), "only recorded topics are held")
		})
	}
}

// Item 4: when the marker cannot say which topics were bound, every data
// topic is held until the operator repairs the state; internal topics flow.
func TestEveryDataTopicHeldWhenMarkerUnreadable(t *testing.T) {
	for _, fault := range []string{"marker chmod 0", "marker damaged", "marker removed"} {
		t.Run(fault, func(t *testing.T) {
			var asked atomic.Int32
			dir, catalog := boundStateDir(t, true, &asked)
			marker := markerPath(filepath.Join(dir, stateFileName))
			switch fault {
			case "marker chmod 0":
				if os.Geteuid() == 0 {
					t.Skip("root reads a mode 0 file")
				}
				require.NoError(t, os.Chmod(marker, 0))
			case "marker damaged":
				require.NoError(t, os.WriteFile(marker, []byte{'{', 0xff}, 0600))
			case "marker removed":
				require.NoError(t, os.Remove(marker))
			}
			damageState(t, dir, "one 0xff byte")
			restarted := New(dir, nil)
			restarted.SetBindingCatalog(catalog)
			require.Error(t, restarted.Load())
			for _, topic := range []string{appTopic, "app:never-bound"} {
				require.True(t, restarted.EnvelopeTopicBound(topic))
				require.ErrorIs(t, restarted.AdmitEnvelope(t.Context(), topic, envelopeBody("held")), ErrFilterUnavailable)
			}
			require.False(t, restarted.EnvelopeTopicBound("mesh:heartbeat"))
			require.NoError(t, restarted.AdmitEnvelope(t.Context(), "mesh:heartbeat", envelopeBody("internal")))
			require.Zero(t, asked.Load())
			require.True(t, restarted.HeldEnvelopeTopics().All)
			require.True(t, OfflineHeldEnvelopeTopics(dir).All)
		})
	}
}

// Item 4: a node that never had an envelope binding keeps the empty marker
// and holds nothing when its state fails.
func TestNeverBoundNodeHoldsNoTopicWhenStateFails(t *testing.T) {
	for _, damage := range []string{"missing", "chmod 0", "one 0xff byte"} {
		t.Run(damage, func(t *testing.T) {
			var asked atomic.Int32
			dir, catalog := boundStateDir(t, false, &asked)
			data, err := os.ReadFile(markerPath(filepath.Join(dir, stateFileName)))
			require.NoError(t, err)
			require.Empty(t, data, "the marker of a node without envelope bindings stays empty")
			damageState(t, dir, damage)
			restarted := New(dir, nil)
			restarted.SetBindingCatalog(catalog)
			require.Error(t, restarted.Load())
			require.False(t, restarted.EnvelopeTopicBound(appTopic))
			require.NoError(t, restarted.AdmitEnvelope(t.Context(), appTopic, envelopeBody("unbound")))
			require.Equal(t, HeldEnvelopeTopics{}, restarted.HeldEnvelopeTopics())
		})
	}
}

// Item 4: the marker names every new envelope topic before the state
// rename, keeps a removed one until the rename, and is exact afterwards.
func TestMarkerRecordsBoundTopicsBeforeStateRename(t *testing.T) {
	var asked atomic.Int32
	reg, entry := decisionRegistry(t, func(w http.ResponseWriter, r *http.Request) {
		asked.Add(1)
		_, _ = w.Write([]byte(`{"admit":true}`))
	})
	path := statePath(reg.path)
	var atRename []string
	failRename := false
	reg.writeRegistry = stateWriter(path, func(step sitesfile.AtomicWriteStep) error {
		if step != sitesfile.AtomicWriteRename {
			return nil
		}
		topics, present, ok := readStateMarker(path)
		require.True(t, present && ok)
		atRename = topics
		if failRename {
			return errors.New("injected crash before the rename")
		}
		return nil
	})
	recorded := func() []string {
		topics, _, ok := readStateMarker(path)
		require.True(t, ok)
		return topics
	}
	entry, _ = reg.Get(entry.Name)
	entry.EnvelopeTopics = []string{appTopic}
	require.NoError(t, reg.Set(entry))
	require.Equal(t, []string{appTopic}, atRename, "recorded before the rename")
	require.Equal(t, []string{appTopic}, recorded())

	entry.EnvelopeTopics = []string{"app:next"}
	failRename = true
	require.Error(t, reg.Set(entry))
	require.Equal(t, []string{appTopic, "app:next"}, atRename)
	require.Equal(t, []string{appTopic, "app:next"}, recorded(), "a crash before the rename over-holds, never under-holds")
	failRename = false
	require.NoError(t, reg.Load())
	require.Equal(t, []string{appTopic}, recorded(), "a valid load repairs the marker")

	entry, _ = reg.Get(entry.Name)
	entry.EnvelopeTopics = nil
	require.NoError(t, reg.Set(entry))
	require.Equal(t, []string{appTopic}, atRename, "a removed topic stays recorded until the rename")
	data, err := os.ReadFile(markerPath(path))
	require.NoError(t, err)
	require.Empty(t, data, "no envelope binding is the empty marker")
}

// Item 5: reserved and internal topics cannot be bound, at set or at load,
// and the refusal is one fixed message.
func TestReservedEnvelopeTopicsCannotBeBound(t *testing.T) {
	for _, topic := range []string{"ordtip:v1", "mesh:heartbeat", "mesh:blocks", "anvil:catalog", "anvil:mainnet"} {
		t.Run(topic, func(t *testing.T) {
			reg, entry := decisionRegistry(t, func(http.ResponseWriter, *http.Request) {})
			entry, _ = reg.Get(entry.Name)
			entry.EnvelopeTopics = []string{topic}
			err := reg.Set(entry)
			var bindingErr *BindingError
			require.ErrorAs(t, err, &bindingErr)
			require.Equal(t, ReservedEnvelopeTopicMessage, bindingErr.Error())
			require.Equal(t, ReservedEnvelopeTopicMessage, bindingErr.OperatorReason())
			require.NotContains(t, err.Error(), topic)
		})
	}
	reg, entry := decisionRegistry(t, func(http.ResponseWriter, *http.Request) {})
	entry, _ = reg.Get(entry.Name)
	entry.EnvelopeTopics = []string{"ordtip:v2"}
	require.NoError(t, reg.Set(entry))
	path := statePath(reg.path)
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	var envelope stateEnvelope
	require.NoError(t, json.Unmarshal(data, &envelope))
	envelope.Payload = json.RawMessage(strings.ReplaceAll(string(envelope.Payload), "ordtip:v2", "ordtip:v1"))
	envelope.Digest = sha256.Sum256(envelope.Payload)
	data, err = json.Marshal(envelope)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, data, 0600))
	loaded := New(filepath.Dir(reg.path), nil)
	loaded.SetBindingCatalog(reg.catalog)
	err = loaded.Load()
	var bindingErr *BindingError
	require.ErrorAs(t, err, &bindingErr)
	require.Equal(t, ReservedEnvelopeTopicMessage, bindingErr.OperatorReason())
	require.False(t, loaded.EnvelopeTopicBound("ordtip:v1"))
}
