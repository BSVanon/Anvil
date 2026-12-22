package sidecar

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestControlIgnoresRetiredFilesAfterMigration(t *testing.T) {
	for _, mode := range []string{"watcher", "explicit reload"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			port, err := net.Listen("tcp4", "127.0.0.1:0")
			require.NoError(t, err)
			addr := port.Addr().String()
			require.NoError(t, port.Close())
			require.NoError(t, os.WriteFile(filepath.Join(dir, "sidecar-control.json"), []byte(fmt.Sprintf(`{"listen":%q}`, addr)), 0600))
			path := filepath.Join(dir, "sidecars.json")
			require.NoError(t, os.WriteFile(path, []byte(`[{"name":"demo","upstream":"http://127.0.0.1:1","events":["chain.tip"]}]`), 0600))
			r := New(dir, nil)
			require.NoError(t, r.Load())
			control := r.EnableControl(dir, ":65535")
			t.Cleanup(control.Close)
			r.ActivateControl()
			waitForStartupCheck(t, control.journal)
			listener := control.listener
			require.NotNil(t, listener)
			key, ok := r.secrets.Secret("demo")
			require.True(t, ok)
			client := &http.Client{Timeout: 3 * time.Second}
			t.Cleanup(client.CloseIdleConnections)
			get := func(id uint64) string {
				t.Helper()
				req, err := http.NewRequest(http.MethodGet, "http://"+addr+"/sidecar/v1/events", nil)
				require.NoError(t, err)
				signEventRequest(req, "demo", key, id, time.Now(), nil)
				resp, err := client.Do(req)
				require.NoError(t, err)
				defer resp.Body.Close()
				require.Equal(t, http.StatusOK, resp.StatusCode)
				body, err := io.ReadAll(resp.Body)
				require.NoError(t, err)
				return string(body)
			}
			body := get(1)
			reload := r.Load
			if mode == "watcher" {
				reload = func() error { return r.load(t.Context(), false) }
			}
			require.NoError(t, os.WriteFile(path, []byte("[]"), 0600))
			require.NoError(t, reload())
			require.NotNil(t, control.listener, "the retired registry closed the listener")
			require.Same(t, listener, control.listener)
			require.Equal(t, body, get(2))
			backups, err := filepath.Glob(filepath.Join(dir, "sidecar-v3101-backup-*"))
			require.NoError(t, err)
			require.Len(t, backups, 1)
			require.NoError(t, os.Rename(backups[0], filepath.Join(dir, "saved-backup")))
			for _, name := range []string{"sidecar-secrets.json", "sidecar-decision-bindings.json", "sidecars.json.pending-key", "sidecars.json.retired-keys"} {
				require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte("{"), 0600))
			}
			require.NoError(t, os.Chmod(filepath.Join(dir, "sidecar-secrets.json"), 0644))
			require.NoError(t, reload())
			require.NoError(t, r.Load())
			require.Same(t, listener, control.listener)
			require.Equal(t, body, get(3))
			require.FileExists(t, path)
			require.FileExists(t, filepath.Join(dir, "sidecar-secrets.json"))
		})
	}
}
