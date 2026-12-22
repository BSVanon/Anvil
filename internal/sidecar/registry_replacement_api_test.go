package sidecar_test

import (
	"crypto/sha256"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/api"
	"github.com/BSVanon/Anvil/internal/overlay/overlaytest"
	"github.com/BSVanon/Anvil/internal/sidecar"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/stretchr/testify/require"
)

const workersRoute = "/admin/sidecars"

type replacementFixture struct {
	dir, registry string
	catalog       sidecar.BindingCatalog
	reg           *sidecar.Registry
	server        *api.Server
}

func newReplacementFixture(t *testing.T) replacementFixture {
	t.Helper()
	dir := t.TempDir()
	catalog := sidecar.BindingCatalog{AdmissionTopics: map[string]bool{"tm_old": true, "tm_new": true}}
	reg := sidecar.New(dir, nil)
	reg.SetBindingCatalog(catalog)
	server := api.NewServer(api.ServerConfig{AuthToken: "operator-token"})
	t.Cleanup(server.Close)
	server.SetSidecars(reg)
	// A completed migration identifies a lost authoritative snapshot even
	// during startup, when there is no prior in-memory registry.
	require.NoError(t, os.WriteFile(filepath.Join(dir, "sidecars.json"), []byte("[]"), 0600))
	require.NoError(t, reg.Load())
	return replacementFixture{dir, filepath.Join(dir, "sidecar-state.json"), catalog, reg, server}
}

func (f replacementFixture) write(t *testing.T, method, topic string, status int) {
	t.Helper()
	route := workersRoute
	if method == http.MethodPut {
		route += "/worker"
	}
	body := `{"name":"worker","upstream":"http://127.0.0.1:1","admission_topics":["` + topic + `"]}`
	request := httptest.NewRequest(method, route, strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-Anvil-Auth", "operator-token")
	response := httptest.NewRecorder()
	f.server.Handler().ServeHTTP(response, request)
	require.Equal(t, status, response.Code, response.Body.String())
	if status == http.StatusAccepted {
		require.JSONEq(t, `{"name":"worker","status":"repair_pending","code":"ERR_SIDECAR_REPAIR_PENDING"}`, response.Body.String())
	}
}

func (f replacementFixture) restart(t *testing.T, reason string) *sidecar.Registry {
	t.Helper()
	reg := sidecar.New(f.dir, nil)
	reg.SetBindingCatalog(f.catalog)
	require.ErrorContains(t, reg.Load(), reason)
	return reg
}

func requirePausedAdmission(t *testing.T, reg *sidecar.Registry, topics ...string) {
	t.Helper()
	tx := overlaytest.FundingTx()
	beef, err := transaction.NewBeefFromTransaction(tx)
	require.NoError(t, err)
	for _, topic := range topics {
		// Check before the call, which can itself pause a binding after a failure.
		require.True(t, reg.AdmissionPaused(topic), "admission for %s was not paused", topic)
		outputs, err := reg.AdmitOutputs(t.Context(), topic, beef, tx.TxID(), []uint32{0})
		require.ErrorIs(t, err, sidecar.ErrFilterUnavailable, topic)
		require.Empty(t, outputs, topic)
	}
}

func TestAdminSidecarReplacementReadbackKeepsBothTopicsPaused(t *testing.T) {
	for _, fault := range []string{"missing", "unreadable"} {
		t.Run(fault, func(t *testing.T) {
			f := newReplacementFixture(t)
			f.write(t, http.MethodPost, "tm_old", http.StatusOK)
			held := f.registry + ".held"
			f.reg.AfterRegistryWriteForTest(func() {
				require.NoError(t, os.Rename(f.registry, held))
				if fault == "unreadable" {
					require.NoError(t, os.Symlink(held, f.registry))
				}
			})
			f.write(t, http.MethodPut, "tm_new", http.StatusAccepted)
			requirePausedAdmission(t, f.reg, "tm_old", "tm_new")
			require.Error(t, f.reg.RegistryWatcherTickForTest(t.Context()))
			requirePausedAdmission(t, f.reg, "tm_old", "tm_new")
			reason := sidecar.StateMissing
			if fault == "unreadable" {
				reason = sidecar.StateUnreadable
			}
			restarted := f.restart(t, reason)
			requirePausedAdmission(t, restarted, "tm_old", "tm_new")
			require.NoError(t, os.Rename(held, f.registry))
			for _, reg := range []*sidecar.Registry{f.reg, restarted} {
				require.NoError(t, reg.RegistryWatcherTickForTest(t.Context()))
				require.False(t, reg.HasAdmissionBinding("tm_old"))
				require.True(t, reg.HasAdmissionBinding("tm_new"))
				require.False(t, reg.AdmissionPaused("tm_new"))
			}
			require.NoFileExists(t, filepath.Join(f.dir, "sidecars.json.pending-key"))
		})
	}
}

func TestAdminSidecarReplacementBindingFailureKeepsTopicsPaused(t *testing.T) {
	f := newReplacementFixture(t)
	f.write(t, http.MethodPost, "tm_old", http.StatusOK)
	f.reg.FailRegistryDirectorySyncForTest()
	f.write(t, http.MethodPut, "tm_new", http.StatusAccepted)
	requirePausedAdmission(t, f.reg, "tm_new")
	require.NoError(t, os.Remove(f.registry))
	requirePausedAdmission(t, f.restart(t, sidecar.StateMissing), "tm_old", "tm_new")
}

func TestAdminSidecarIncompleteIntentRefusesStartupAndPausesAdmission(t *testing.T) {
	for _, fault := range []string{"shortened", "missing"} {
		t.Run(fault, func(t *testing.T) {
			f := newReplacementFixture(t)
			f.catalog.LookupServices = map[string]bool{"ls_view": true}
			f.reg.SetBindingCatalog(f.catalog)
			f.write(t, http.MethodPost, "tm_old", http.StatusOK)
			f.reg.FailRegistryDirectorySyncForTest()
			entry := sidecar.DefaultEntry("worker", "http://127.0.0.1:1")
			entry.LookupServices = []string{"ls_view"}
			entry.AdmissionTopics = []string{"tm_new"}
			require.ErrorIs(t, f.reg.Set(entry), sidecar.ErrRepairPending)

			data, err := os.ReadFile(f.registry)
			require.NoError(t, err)
			var envelope struct {
				State json.RawMessage   `json:"state"`
				Hash  [sha256.Size]byte `json:"sha256"`
			}
			require.NoError(t, json.Unmarshal(data, &envelope))
			var payload map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(envelope.State, &payload))
			require.Contains(t, payload, "bindings")
			if fault == "shortened" {
				payload["bindings"] = json.RawMessage(`[["ls_view"]]`)
			} else {
				delete(payload, "bindings")
			}
			envelope.State, err = json.Marshal(payload)
			require.NoError(t, err)
			envelope.Hash = sha256.Sum256(envelope.State)
			damaged, err := json.Marshal(envelope)
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(f.registry, damaged, 0600))

			restarted := f.restart(t, sidecar.StateDamaged)
			requirePausedAdmission(t, restarted, "tm_old", "tm_new")
			require.Error(t, restarted.RegistryWatcherTickForTest(t.Context()))
			requirePausedAdmission(t, restarted, "tm_new")
			require.NoError(t, os.WriteFile(f.registry, data, 0600))
			require.NoError(t, restarted.RegistryWatcherTickForTest(t.Context()))
			require.True(t, restarted.HasAdmissionBinding("tm_new"))
			require.False(t, restarted.AdmissionPaused("tm_new"))
		})
	}
}

func TestAdminSidecarReadbackAndIntentLossKeepsLiveTopicsPaused(t *testing.T) {
	for _, method := range []string{http.MethodPost, http.MethodPut} {
		t.Run(method, func(t *testing.T) {
			f := newReplacementFixture(t)
			topics := []string{"tm_new"}
			if method == http.MethodPut {
				f.write(t, http.MethodPost, "tm_old", http.StatusOK)
				topics = append(topics, "tm_old")
			}
			held := f.registry + ".held"
			f.reg.AfterRegistryWriteForTest(func() {
				require.NoError(t, os.Rename(f.registry, held))
				require.NoFileExists(t, filepath.Join(f.dir, "sidecars.json.pending-key"))
			})
			f.write(t, method, "tm_new", http.StatusAccepted)
			requirePausedAdmission(t, f.reg, topics...)
			require.Error(t, f.reg.RegistryWatcherTickForTest(t.Context()))
			requirePausedAdmission(t, f.reg, topics...)
			require.NoError(t, os.Rename(held, f.registry))
			require.NoError(t, f.reg.RegistryWatcherTickForTest(t.Context()))
			require.True(t, f.reg.HasAdmissionBinding("tm_new"))
			require.False(t, f.reg.AdmissionPaused("tm_new"))
		})
	}
}

func TestAdminSidecarPendingBindingSurvivesMissingRegistryAtRestart(t *testing.T) {
	for _, saved := range []string{"absent", "older", "unreadable"} {
		t.Run(saved, func(t *testing.T) {
			f := newReplacementFixture(t)
			if saved == "older" {
				f.write(t, http.MethodPost, "tm_old", http.StatusOK)
			}
			held := f.registry + ".held"
			f.reg.AfterRegistryWriteForTest(func() {
				require.NoError(t, os.Rename(f.registry, held))
			})
			method := http.MethodPost
			if saved == "older" {
				method = http.MethodPut
			}
			f.write(t, method, "tm_new", http.StatusAccepted)
			require.True(t, f.reg.HasAdmissionBinding("tm_new"))
			bindings := filepath.Join(f.dir, "sidecar-decision-bindings.json")
			switch saved {
			case "older":
				require.NoError(t, os.WriteFile(bindings, []byte(`[null,["tm_old"]]`), 0600))
			case "unreadable":
				require.NoError(t, os.Mkdir(bindings, 0700))
			}
			restarted := f.restart(t, sidecar.StateMissing)
			requirePausedAdmission(t, restarted, "tm_new")
			if saved == "older" {
				requirePausedAdmission(t, restarted, "tm_old")
			}
			require.NoError(t, os.Rename(held, f.registry))
			require.NoError(t, restarted.Load())
			require.False(t, restarted.AdmissionPaused("tm_new"))
			require.NoFileExists(t, filepath.Join(f.dir, "sidecars.json.pending-key"))
		})
	}
}
