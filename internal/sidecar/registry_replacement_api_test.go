package sidecar_test

import (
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
	return replacementFixture{dir, filepath.Join(dir, "sidecars.json"), catalog, reg, server}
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
		require.Contains(t, response.Body.String(), "ERR_SIDECAR_REPAIR_PENDING")
	}
}

func (f replacementFixture) restart(t *testing.T, missing bool) *sidecar.Registry {
	t.Helper()
	reg := sidecar.New(f.dir, nil)
	reg.SetBindingCatalog(f.catalog)
	if err := reg.Load(); missing {
		require.NoError(t, err)
	} else {
		require.True(t, sidecar.IsRegistryRejection(err), "got %v", err)
	}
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
			restarted := f.restart(t, fault == "missing")
			requirePausedAdmission(t, restarted, "tm_old", "tm_new")
			require.NoError(t, os.Rename(held, f.registry))
			for _, reg := range []*sidecar.Registry{f.reg, restarted} {
				require.NoError(t, reg.RegistryWatcherTickForTest(t.Context()))
				require.False(t, reg.HasAdmissionBinding("tm_old"))
				require.True(t, reg.HasAdmissionBinding("tm_new"))
				require.False(t, reg.AdmissionPaused("tm_new"))
			}
			require.NoFileExists(t, f.registry+".pending-key")
		})
	}
}

func TestAdminSidecarReplacementBindingFailureKeepsTopicsPaused(t *testing.T) {
	f := newReplacementFixture(t)
	f.write(t, http.MethodPost, "tm_old", http.StatusOK)
	bindings := filepath.Join(f.dir, "sidecar-decision-bindings.json")
	require.NoError(t, os.Remove(bindings))
	require.NoError(t, os.Mkdir(bindings, 0700))
	f.write(t, http.MethodPut, "tm_new", http.StatusAccepted)
	requirePausedAdmission(t, f.reg, "tm_new")
	require.NoError(t, os.Remove(f.registry))
	require.NoError(t, os.Remove(bindings))
	requirePausedAdmission(t, f.restart(t, true), "tm_old", "tm_new")
}

func TestAdminSidecarIncompleteIntentRefusesStartupAndPausesAdmission(t *testing.T) {
	for _, fault := range []string{"shortened", "missing"} {
		t.Run(fault, func(t *testing.T) {
			f := newReplacementFixture(t)
			f.catalog.LookupServices = map[string]bool{"ls_view": true}
			f.reg.SetBindingCatalog(f.catalog)
			f.write(t, http.MethodPost, "tm_old", http.StatusOK)
			bindings := filepath.Join(f.dir, "sidecar-decision-bindings.json")
			require.NoError(t, os.Remove(bindings))
			require.NoError(t, os.Mkdir(bindings, 0700))
			entry := sidecar.DefaultEntry("worker", "http://127.0.0.1:1")
			entry.LookupServices = []string{"ls_view"}
			entry.AdmissionTopics = []string{"tm_new"}
			require.ErrorIs(t, f.reg.Set(entry), sidecar.ErrRepairPending)

			path := f.registry + ".pending-key"
			data, err := os.ReadFile(path)
			require.NoError(t, err)
			var intent map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(data, &intent))
			require.Contains(t, intent, "PreviousBindings")
			if fault == "shortened" {
				intent["Bindings"] = json.RawMessage(`[["ls_view"]]`)
			} else {
				delete(intent, "Bindings")
			}
			damaged, err := json.Marshal(intent)
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(path, damaged, 0600))
			require.NoError(t, os.Rename(f.registry, f.registry+".held"))

			restarted := sidecar.New(f.dir, nil)
			restarted.SetBindingCatalog(f.catalog)
			require.ErrorIs(t, restarted.Load(), sidecar.ErrSavedDecisionBindings)
			requirePausedAdmission(t, restarted, "tm_old", "tm_new")

			require.NoError(t, os.Rename(f.registry+".held", f.registry))
			require.Error(t, restarted.RegistryWatcherTickForTest(t.Context()))
			requirePausedAdmission(t, restarted, "tm_new")
			require.NoError(t, os.WriteFile(path, data, 0600))
			require.NoError(t, os.Remove(bindings))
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
				require.NoError(t, os.Remove(f.registry+".pending-key"))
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
