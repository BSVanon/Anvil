package api

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/sidecar"
	"github.com/stretchr/testify/require"
)

const adminSidecarsPath = "/admin/sidecars"

func TestAdminSidecarCRUD(t *testing.T) {
	dir := t.TempDir()
	var logs bytes.Buffer
	_, node, wallet := newKeyWallet(t)
	_, operator, operatorWallet := newKeyWallet(t)
	_, _, stranger := newKeyWallet(t)
	srv := NewServer(ServerConfig{AuthToken: "token", Wallet: wallet, IdentityPub: node,
		Admin: AdminConfig{OperatorKeys: []string{operator}}})
	t.Cleanup(srv.Close)
	reg := sidecar.New(dir, slog.New(slog.NewTextHandler(&logs, nil)))
	reg.SetBindingCatalog(sidecar.BindingCatalog{AdmissionTopics: map[string]bool{"tm_sample": true}})
	srv.SetSidecars(reg)
	call := func(method, path, body string, want int) string {
		t.Helper()
		rec := tokenAdminRequest(srv, method, path, "token", body)
		require.Equal(t, want, rec.Code, rec.Body.String())
		return rec.Body.String()
	}
	path := adminSidecarsPath + "/worker"
	file := filepath.Join(dir, "sidecar-state.json")
	read := func() []byte {
		t.Helper()
		data, err := os.ReadFile(file)
		require.NoError(t, err)
		stat, err := os.Stat(file)
		require.NoError(t, err)
		require.Equal(t, os.FileMode(0600), stat.Mode().Perm())
		return data
	}
	require.JSONEq(t, `{"sidecars":[]}`, call(http.MethodGet, adminSidecarsPath, "", 200))
	beforeDoctor := call(http.MethodGet, "/admin/doctor", "", 200)
	require.NotContains(t, beforeDoctor, "sidecar.")
	require.NotContains(t, call(http.MethodGet, "/admin/node", "", 200), `"sidecars"`)

	status, _ := directAdminFetch(t, directAdminClient(stranger, srv), http.MethodGet, adminSidecarsPath, nil, nil)
	require.Equal(t, http.StatusForbidden, status)
	status, body := directAdminFetch(t, directAdminClient(operatorWallet, srv), http.MethodPost, adminSidecarsPath,
		map[string]any{"name": "worker", "upstream": "http://127.0.0.1:1", "admission_topics": []string{"tm_sample"}}, nil)
	require.Equal(t, http.StatusOK, status, body)
	secret, err := sidecar.LocalSecret(dir, "worker", false)
	require.NoError(t, err)
	assertSafe := func(body string) {
		t.Helper()
		require.NotContains(t, body, secret)
		require.NotContains(t, body, "127.0.0.1:1")
		require.NotContains(t, body, dir)
		require.NotContains(t, body, `"base_path"`)
		require.NotContains(t, body, `"health_path"`)
	}
	assertSafe(body)
	assertSafe(call(http.MethodGet, adminSidecarsPath, "", 200))
	var listing struct{ Sidecars []sidecar.Diagnostic }
	require.NoError(t, json.Unmarshal([]byte(call(http.MethodGet, adminSidecarsPath, "", 200)), &listing))
	require.Len(t, listing.Sidecars, 1)
	require.Equal(t, "worker", listing.Sidecars[0].Name)
	require.Equal(t, []string{"tm_sample"}, listing.Sidecars[0].UnavailableBindings)
	doctor := call(http.MethodGet, "/admin/doctor", "", 200)
	require.Contains(t, doctor, `"id":"sidecar.worker"`)
	require.Contains(t, doctor, `"last_error":"unavailable"`)
	require.Contains(t, doctor, `"unavailable_bindings":["tm_sample"]`)
	assertSafe(doctor)
	assertSafe(call(http.MethodGet, "/admin/node", "", 200))
	require.Contains(t, call(http.MethodGet, "/admin/node", "", 200), `"sidecars"`)

	reloaded := sidecar.New(dir, nil)
	reloaded.SetBindingCatalog(sidecar.BindingCatalog{AdmissionTopics: map[string]bool{"tm_sample": true}})
	checkReload := func(n int, description string) {
		t.Helper()
		require.NoError(t, reloaded.Load())
		require.Equal(t, reg.List(), reloaded.List())
		require.Len(t, reloaded.List(), n)
		if n != 0 {
			require.Equal(t, description, reloaded.List()[0].Description)
		}
	}
	checkReload(1, "")
	before := read()
	for _, tc := range []struct{ method, path, body, reason string }{
		{http.MethodPost, adminSidecarsPath, `{"name":"worker","upstream":"http://127.0.0.1:1"}`, "already configured"},
		{http.MethodPut, path, `{"name":"other"}`, "match the route"},
		{http.MethodPut, path, `{"name":"worker","upstream":"http://user:` + secret + `@127.0.0.1:1"}`, "invalid sidecar upstream"},
		{http.MethodPut, path, `{"name":"worker","upstream":"http://127.0.0.1:1","lookup_services":["ls_invalid/` + secret + `"]}`, "declared and hosted"},
		{http.MethodPut, path, `{"name":"worker","upstream":"http://127.0.0.1:1","envelope_topics":["mesh:heartbeat"]}`, sidecar.ReservedEnvelopeTopicMessage},
		{http.MethodPut, path, `{"name":"worker","secret":"` + secret + `"}`, "invalid sidecar field"},
		{http.MethodDelete, adminSidecarsPath + "/missing", "", "not configured"},
	} {
		body := call(tc.method, tc.path, tc.body, 400)
		require.Contains(t, body, tc.reason)
		assertSafe(body)
		require.Equal(t, before, read())
	}
	replacement := `{"name":"worker","upstream":"http://127.0.0.1:1","description":"updated"}`
	assertSafe(call(http.MethodPut, path, replacement, 200))
	checkReload(1, "updated")
	same, err := sidecar.LocalSecret(dir, "worker", false)
	require.NoError(t, err)
	require.True(t, secret == same)
	assertSafe(call(http.MethodDelete, path, "", 200))
	checkReload(0, "")
	_, ok := sidecar.NewSecrets(dir).Secret("worker")
	require.False(t, ok)
	require.NotContains(t, call(http.MethodGet, "/admin/doctor", "", 200), "sidecar.")
	require.NotContains(t, call(http.MethodGet, "/admin/node", "", 200), `"sidecars"`)
	require.False(t, strings.Contains(logs.String(), secret))
}

func TestSidecarAdminDeniedForEveryScopeCombination(t *testing.T) {
	f := newScopedFixture(t, sidecarInventoryServer(t), 0)
	caller := f.add(t, "caller", nil, []string{"envelope.stored"})
	flags := []string{sidecar.ScopePublish, sidecar.ScopeOverlaySubmit, sidecar.ScopeBroadcast,
		sidecar.ScopePrivateRead, sidecar.ScopeAdminRead, sidecar.ScopeAdminWrite, sidecar.ScopeWatch}
	for mask := 0; mask < 1<<len(flags); mask++ {
		caller.entry.Scopes = nil
		for i, scope := range flags {
			if mask&(1<<i) != 0 {
				caller.entry.Scopes = append(caller.entry.Scopes, scope)
			}
		}
		require.NoError(t, f.Set(caller.entry))
		want := http.StatusUnauthorized
		if mask == 0 {
			want = http.StatusNotFound // the events-only listener has no scoped dispatcher
		}
		for _, pattern := range []string{"GET /admin/sidecars", "POST /admin/sidecars", "PUT /admin/sidecars/{name}", "DELETE /admin/sidecars/{name}"} {
			method, path := sampleSidecarRoute(pattern)
			require.Equal(t, want, f.call(t, caller, method, path, nil).status, "%d %s", mask, pattern)
		}
	}
}

func TestAdminSidecarMutationOutcomes(t *testing.T) {
	for _, fault := range []string{"state", "lock"} {
		t.Run(fault, func(t *testing.T) {
			dir := t.TempDir()
			srv := NewServer(ServerConfig{AuthToken: "token"})
			t.Cleanup(srv.Close)
			r := sidecar.New(dir, nil)
			catalog := sidecar.BindingCatalog{AdmissionTopics: map[string]bool{"tm_sample": true}}
			r.SetBindingCatalog(catalog)
			srv.SetSidecars(r)
			files := map[string]string{"state": "sidecar-state.json", "lock": "sidecars.json.lock"}
			path := filepath.Join(dir, files[fault])
			if fault == "state" {
				seedEmptySidecarState(t, dir)
				require.NoError(t, r.Load())
				require.NoError(t, os.Rename(path, path+".held"))
			}
			require.NoError(t, os.Mkdir(path, 0700))
			body := `{"name":"worker","upstream":"http://127.0.0.1:1","admission_topics":["tm_sample"]}`
			w := tokenAdminRequest(srv, http.MethodPost, adminSidecarsPath, "token", body)
			require.Equal(t, http.StatusServiceUnavailable, w.Code, w.Body.String())
			require.Contains(t, w.Body.String(), "ERR_SIDECAR_WRITE_REJECTED")
			require.Empty(t, r.List())
			// A damaged state fails closed for all declared admission topics.
			if fault == "state" {
				require.True(t, r.AdmissionPaused("tm_sample"))
			} else {
				require.False(t, r.HasDecisionBindings())
			}
			_, ok := sidecar.NewSecrets(dir).Secret("worker")
			require.False(t, ok)
			require.NoError(t, os.Remove(path))

			if fault == "state" {
				require.NoError(t, os.Rename(path+".held", path))
			}
			w = tokenAdminRequest(srv, http.MethodPost, adminSidecarsPath, "token", body)
			require.Equal(t, http.StatusOK, w.Code, w.Body.String())
			restarted := sidecar.New(dir, nil)
			restarted.SetBindingCatalog(catalog)
			require.NoError(t, restarted.Load())
			require.Len(t, restarted.List(), 1)
			require.True(t, restarted.HasDecisionBindings())
			_, ok = sidecar.NewSecrets(dir).Secret("worker")
			require.True(t, ok)
		})
	}
}

func TestAdminSidecarMissingRegistryKeepsAdmissionBinding(t *testing.T) {
	dir := t.TempDir()
	srv := NewServer(ServerConfig{AuthToken: "token"})
	t.Cleanup(srv.Close)
	r := sidecar.New(dir, nil)
	r.SetBindingCatalog(sidecar.BindingCatalog{AdmissionTopics: map[string]bool{"tm_sample": true}})
	srv.SetSidecars(r)
	add := func(body string) int {
		return tokenAdminRequest(srv, http.MethodPost, adminSidecarsPath, "token", body).Code
	}
	require.Equal(t, 200, add(`{"name":"filter","upstream":"http://127.0.0.1:1","admission_topics":["tm_sample"]}`))
	file := filepath.Join(dir, "sidecar-state.json")
	require.NoError(t, os.Remove(file))
	require.Equal(t, 503, add(`{"name":"unrelated","upstream":"http://127.0.0.1:1"}`))
	require.NoFileExists(t, file)
	require.True(t, r.HasDecisionBindings())
	out, err := r.AdmitOutputs(t.Context(), "tm_sample", nil, nil, []uint32{1})
	require.Error(t, err)
	require.Empty(t, out)
	seedEmptySidecarState(t, dir)
	require.NoError(t, r.Load())
	require.False(t, r.HasDecisionBindings())
}

func seedEmptySidecarState(t *testing.T, dir string) {
	t.Helper()
	source := t.TempDir()
	empty := sidecar.New(source, nil)
	require.NoError(t, empty.Add(sidecar.DefaultEntry("unused", "http://127.0.0.1:1")))
	require.NoError(t, empty.Remove("unused"))
	data, err := os.ReadFile(filepath.Join(source, "sidecar-state.json"))
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "sidecar-state.json"), data, 0600))
}

func TestAdminSidecarPersistedBindingRejectionIsStorageError(t *testing.T) {
	dir := t.TempDir()
	srv := NewServer(ServerConfig{AuthToken: "token"})
	t.Cleanup(srv.Close)
	srv.SetSidecars(sidecar.New(dir, nil))
	registry := filepath.Join(dir, "sidecars.json")
	bad := []byte(`[{"name":"worker","upstream":"http://127.0.0.1:1","admission_topics":["tm_undeclared"]}]`)
	require.NoError(t, os.WriteFile(registry, bad, 0600))
	rec := tokenAdminRequest(srv, http.MethodPut, adminSidecarsPath+"/worker", "token",
		`{"name":"worker","upstream":"http://127.0.0.1:1"}`)
	require.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), "ERR_SIDECAR_WRITE_REJECTED")
	require.NotContains(t, rec.Body.String(), "tm_undeclared")
	after, err := os.ReadFile(registry)
	require.NoError(t, err)
	require.Equal(t, bad, after)
}

func TestScopedAdminReadOmitsSidecarDiagnostics(t *testing.T) {
	srv := NewServer(ServerConfig{AuthToken: "token"})
	t.Cleanup(srv.Close)
	f := newScopedFixture(t, srv, 0)
	f.SetBindingCatalog(sidecar.BindingCatalog{AdmissionTopics: map[string]bool{"tm_hidden": true}})
	entry := sidecar.DefaultEntry("hidden-worker", "http://127.0.0.1:1")
	entry.Advertise = false
	entry.AdmissionTopics = []string{"tm_hidden"}
	require.NoError(t, f.Add(entry))
	caller := f.add(t, "scoped-reader", []string{sidecar.ScopeAdminRead}, nil)
	for _, tc := range []struct{ path, marker string }{
		{"/admin/node", `"sidecars"`},
		{"/admin/doctor", `"id":"sidecar.hidden-worker"`},
	} {
		operator := tokenAdminRequest(srv, http.MethodGet, tc.path, "token", "")
		require.Equal(t, http.StatusOK, operator.Code, operator.Body.String())
		for _, value := range []string{tc.marker, "hidden-worker", `"last_error":"unavailable"`, "tm_hidden"} {
			require.Contains(t, operator.Body.String(), value)
		}
		scoped := f.call(t, caller, http.MethodGet, tc.path, nil)
		require.Equal(t, http.StatusOK, scoped.status, scoped.body)
		for _, value := range []string{tc.marker, "hidden-worker", "scoped-reader", "unavailable_bindings", "tm_hidden"} {
			require.NotContains(t, scoped.body, value)
		}
	}
}
