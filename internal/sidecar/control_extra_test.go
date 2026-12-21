package sidecar

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestControlPortConflictThenRecovery(t *testing.T) {
	dir := t.TempDir()
	blocker, err := net.Listen("tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { blocker.Close() })
	addr := blocker.Addr().String()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "sidecar-control.json"), []byte(fmt.Sprintf(`{"listen":%q}`, addr)), 0644))
	registry := New(dir, nil)
	control := registry.EnableControl(dir, ":65535")
	t.Cleanup(control.Close)
	entry := DefaultEntry("demo", "http://127.0.0.1:1")
	entry.Events = []string{"chain.tip"}
	require.NoError(t, registry.Add(entry))
	require.Nil(t, control.listener, "the busy port leaves no listener")
	require.True(t, control.warned.Load())

	require.NoError(t, blocker.Close())
	control.retryListener()
	control.mu.Lock()
	defer control.mu.Unlock()
	require.NotNil(t, control.listener)
	require.False(t, control.warned.Load())
}

// signedGet starts a long poll over real HTTP and returns its outcome channel.
func (f controlFixture) signedGet(ctx context.Context, query string, id uint64) <-chan int {
	status := make(chan int, 1)
	go func() {
		defer close(status)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+f.addr+"/sidecar/v1/events"+query, nil)
		if err != nil {
			return
		}
		signEventRequest(req, f.entry.Name, f.secret, id, time.Now(), nil)
		client := &http.Client{Timeout: 8 * time.Second}
		defer client.CloseIdleConnections()
		resp, err := client.Do(req)
		if err != nil {
			return
		}
		resp.Body.Close()
		status <- resp.StatusCode
	}()
	return status
}

func (f controlFixture) readSlots() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.reads[f.entry.Name]
}

func TestReadSlotReleasedOnClientDisconnect(t *testing.T) {
	f := eventControl(t, "chain.tip")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f.signedGet(ctx, "?wait=30", 1)
	require.Eventually(t, func() bool { return f.readSlots() == 1 }, 3*time.Second, 10*time.Millisecond)
	cancel()
	require.Eventually(t, func() bool { return f.readSlots() == 0 }, 3*time.Second, 10*time.Millisecond)
}

func TestLongPollGets401WhenEntryChanges(t *testing.T) {
	f := eventControl(t, "chain.tip")
	status := f.signedGet(context.Background(), "?wait=30", 1)
	require.Eventually(t, func() bool { return f.readSlots() == 1 }, 3*time.Second, 10*time.Millisecond)
	f.entry.Events = []string{"chain.tip", "chain.reorg"}
	require.NoError(t, f.registry.Set(f.entry))
	select {
	case code := <-status:
		require.Equal(t, http.StatusUnauthorized, code)
	case <-time.After(4 * time.Second):
		t.Fatal("long poll survived its entry changing")
	}
}

// Authentication reads the in-memory snapshot: removing the file changes
// nothing until a reload, and a rotation on disk takes effect on the next
// refresh, retiring the old secret.
func TestRequestAuthUsesSecretSnapshot(t *testing.T) {
	f := eventControl(t, "chain.tip")
	get := func(secret string, id uint64) int {
		w := httptest.NewRecorder()
		f.withAuth(f.serveEvents)(w, eventRequest("/sidecar/v1/events", f.entry.Name, secret, id, time.Now(), nil))
		return w.Code
	}
	require.Equal(t, http.StatusOK, get(f.secret, 1))
	path := f.registry.secrets.path
	require.NoError(t, os.Rename(path, path+".saved"))
	require.Equal(t, http.StatusOK, get(f.secret, 2), "no per-request file read")
	require.NoError(t, os.Rename(path+".saved", path))

	rotated := rotateWithSameMetadata(t, path, f.entry.Name)
	require.Equal(t, http.StatusOK, get(f.secret, 3), "the snapshot lags until refreshed")
	f.registry.secrets.refreshIfChanged()
	require.Equal(t, http.StatusUnauthorized, get(f.secret, 4))
	require.Equal(t, http.StatusOK, get(rotated, 5))

	otherInstance, err := randomHex(16)
	require.NoError(t, err)
	require.NotEqual(t, f.entry.instance, otherInstance)
	require.NoError(t, writeJSON(path, map[string]credential{
		f.entry.Name: {Key: rotated, Instance: otherInstance},
	}))
	f.registry.secrets.refreshIfChanged()
	require.Equal(t, http.StatusUnauthorized, get(rotated, 6), "another instance's key cannot authenticate")
}

func TestControlSecretSnapshot(t *testing.T) {
	r := New(t.TempDir(), nil)
	require.NoError(t, r.Add(DefaultEntry("demo", exampleUpstream)))
	entry, ok := r.Get("demo")
	require.True(t, ok)
	r.secrets.refreshIfChanged()
	original, ok := r.secrets.snapshotSecret(entry)
	require.True(t, ok)
	rotated := rotateWithSameMetadata(t, r.secrets.path, entry.Name)
	r.secrets.refreshIfChanged()
	current, ok := r.secrets.snapshotSecret(entry)
	require.True(t, ok && current == rotated && current != original)
	require.NoError(t, os.Chmod(r.secrets.path, 0644))
	r.secrets.refreshIfChanged()
	_, ok = r.secrets.snapshotSecret(entry)
	require.False(t, ok, "invalid permissions clear the snapshot")
	require.NoError(t, os.Chmod(r.secrets.path, 0600))
	r.secrets.refreshIfChanged()
	current, ok = r.secrets.snapshotSecret(entry)
	require.True(t, ok && current == rotated)
}

func rotateWithSameMetadata(t *testing.T, path, name string) string {
	t.Helper()
	before, err := os.Stat(path)
	require.NoError(t, err)
	saved, err := os.ReadFile(path)
	require.NoError(t, err)
	staged := NewSecrets(t.TempDir())
	require.NoError(t, os.WriteFile(staged.path, saved, 0600))
	rotated, err := staged.Rotate(name)
	require.NoError(t, err)
	data, err := os.ReadFile(staged.path)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, data, 0600))
	require.NoError(t, os.Chtimes(path, before.ModTime(), before.ModTime()))
	after, err := os.Stat(path)
	require.NoError(t, err)
	require.True(t, os.SameFile(before, after), "fixture must keep the same inode")
	require.Equal(t, before.ModTime(), after.ModTime())
	require.Equal(t, before.Size(), after.Size())
	return rotated
}
