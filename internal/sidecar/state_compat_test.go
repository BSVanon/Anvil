package sidecar

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

const (
	unifiedFile         = "sidecar-state.json"
	v3101ArchivePattern = "sidecar-v3101-backup-*"
)

func legacyStateFixture(t *testing.T, dir string) map[string]string {
	t.Helper()
	a := strings.Repeat("a", 32)
	keyA, keyB := strings.Repeat("1", 64), strings.Repeat("2", 64)
	files := map[string]string{
		"sidecars.json": fmt.Sprintf(`[
			{"name":"a","upstream":"http://127.0.0.1:1","instance":%q,"credential_bound":true,"admission_topics":["tm_new"]},
			{"name":"b","upstream":"http://127.0.0.1:2","lookup_services":["ls_b"]}
		]`, a),
		"sidecar-secrets.json":           fmt.Sprintf(`{"a":{"key":%q,"instance":%q},"b":%q}`, keyA, a, keyB),
		"sidecars.json.pending-key":      fmt.Sprintf(`{"Name":"a","Instance":%q,"Secret":%q,"Bindings":[["ls_b"],["tm_new"]]}`, a, keyA),
		"sidecars.json.retired-keys":     `{"a":"*","removed":"` + strings.Repeat("3", 64) + `"}`,
		"sidecar-decision-bindings.json": `[["ls_b"],null]`,
	}
	for name, data := range files {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(data), 0600))
	}
	return files
}

func stateFixtureRegistry(dir string) *Registry {
	r := New(dir, nil)
	r.SetBindingCatalog(BindingCatalog{
		LookupServices:  map[string]bool{"ls_b": true},
		AdmissionTopics: map[string]bool{"tm_new": true, "tm_other": true},
	})
	return r
}

func TestUnifiedStateMigratesV3101Once(t *testing.T) {
	dir := t.TempDir()
	files := legacyStateFixture(t, dir)
	r := stateFixtureRegistry(dir)
	require.NoError(t, r.Load())
	path := filepath.Join(dir, unifiedFile)
	before, err := os.ReadFile(path)
	require.NoError(t, err)
	info, err := os.Stat(path)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0600), info.Mode())

	backups, err := filepath.Glob(filepath.Join(dir, v3101ArchivePattern))
	require.NoError(t, err)
	require.Len(t, backups, 1)
	for name, data := range files {
		require.NoFileExists(t, filepath.Join(dir, name))
		saved, err := os.ReadFile(filepath.Join(backups[0], name))
		require.NoError(t, err)
		require.Equal(t, data, string(saved))
	}

	// Reappearing legacy files cannot take part in startup again.
	require.NoError(t, os.WriteFile(filepath.Join(dir, "sidecars.json.pending-key"), []byte("{"), 0600))
	next := stateFixtureRegistry(dir)
	require.NoError(t, next.Load())
	after, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, before, after)
	backupsAfter, err := filepath.Glob(filepath.Join(dir, v3101ArchivePattern))
	require.NoError(t, err)
	require.Equal(t, backups, backupsAfter)
	require.Equal(t, []string{"tm_new"}, next.List()[0].AdmissionTopics)
	require.Equal(t, []string{"ls_b"}, next.List()[1].LookupServices)
	for name, key := range map[string]string{"a": strings.Repeat("1", 64), "b": strings.Repeat("2", 64)} {
		actual, err := LocalSecret(dir, name, false)
		require.NoError(t, err)
		require.True(t, actual == key)
	}
}

func TestUnifiedStateDamageBlocksAndRecoversForwarding(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer upstream.Close()
	for _, kind := range []string{"truncated", "valid-json-corruption", "permissions"} {
		t.Run(kind, func(t *testing.T) {
			r, entry := healthyGeneration(t, upstream.URL)
			path := filepath.Join(filepath.Dir(r.path), unifiedFile)
			good, err := os.ReadFile(path)
			require.NoError(t, err)
			switch kind {
			case "truncated":
				require.NoError(t, os.WriteFile(path, good[:len(good)/2], 0600))
			case "valid-json-corruption":
				changed := strings.Replace(string(good), entry.Upstream, "http://127.0.0.1:1", 1)
				require.NotEqual(t, string(good), changed)
				require.NoError(t, os.WriteFile(path, []byte(changed), 0600))
			case "permissions":
				require.NoError(t, os.Chmod(path, 0644))
			}
			forward := func() *Failure {
				req := httptest.NewRequest(http.MethodGet, "/svc/"+entry.Name+"/hello", nil)
				return r.Forward(httptest.NewRecorder(), req, entry, Caller{})
			}
			require.NotNil(t, forward()) // Even before the watcher runs.
			damaged, err := os.ReadFile(path)
			require.NoError(t, err)
			info, err := os.Stat(path)
			require.NoError(t, err)
			require.Error(t, r.Load())
			require.Error(t, r.Remove(entry.Name))
			next := New(filepath.Dir(r.path), nil)
			require.Error(t, next.Load())
			unchanged, err := os.ReadFile(path)
			require.NoError(t, err)
			require.Equal(t, damaged, unchanged)
			after, err := os.Stat(path)
			require.NoError(t, err)
			require.True(t, os.SameFile(info, after))
			require.Equal(t, info.Mode(), after.Mode())
			require.NoError(t, os.WriteFile(path, good, 0600))
			require.NoError(t, os.Chmod(path, 0600))
			require.NoError(t, r.Load())
			r.services[entry.Name].status.Healthy = true
			require.Nil(t, forward())
		})
	}
}

type replaceLockContext struct {
	context.Context
	calls   int
	replace func()
}

func (ctx *replaceLockContext) Err() error {
	ctx.calls++
	if ctx.calls == 2 {
		ctx.replace()
	}
	return ctx.Context.Err()
}

func TestUnifiedStateLockRejectsReplacedPath(t *testing.T) {
	for _, kind := range []string{"regular", "symlink", "directory"} {
		t.Run(kind, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "state")
			lock := path + ".lock"
			ctx := &replaceLockContext{Context: t.Context(), replace: func() {
				require.NoError(t, os.Rename(lock, lock+".old"))
				switch kind {
				case "regular":
					require.NoError(t, os.WriteFile(lock, nil, 0600))
				case "symlink":
					require.NoError(t, os.Symlink(lock+".old", lock))
				case "directory":
					require.NoError(t, os.Mkdir(lock, 0700))
				}
			}}
			require.ErrorIs(t, withSidecarLock(ctx, path, true, func(bool) error {
				t.Error("entered the transaction on a replaced lock")
				return nil
			}), errSidecarFile)
			if kind != "regular" {
				require.ErrorIs(t, withSidecarLock(t.Context(), path, true, func(bool) error {
					t.Error("opened a non-regular lock")
					return nil
				}), errSidecarFile)
			}
		})
	}
}

func TestUnifiedStateDoesNotTrustTamperedLegacyPolicy(t *testing.T) {
	dir := t.TempDir()
	legacyStateFixture(t, dir)
	path := filepath.Join(dir, "sidecars.json.pending-key")
	intent, err := readKeyIntent(filepath.Join(dir, "sidecars.json"))
	require.NoError(t, err)
	intent.Bindings = &[bindingKinds][]string{}
	require.NoError(t, writeJSON(path, intent))
	registry := filepath.Join(dir, "sidecars.json")
	require.NoError(t, os.Rename(registry, registry+".held"))
	r := stateFixtureRegistry(dir)
	require.Error(t, r.Load())
	require.True(t, r.HasAdmissionBinding("tm_new"))
	require.True(t, r.AdmissionPaused("tm_new"))
	require.NoFileExists(t, filepath.Join(dir, unifiedFile))
	require.NoError(t, os.Rename(registry+".held", registry))
	require.NoError(t, r.Load())
	require.True(t, r.HasAdmissionBinding("tm_new"))
}
