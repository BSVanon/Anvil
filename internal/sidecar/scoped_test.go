package sidecar

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestScopedEntryValidationAndCopies(t *testing.T) {
	dir := t.TempDir()
	r := New(dir, nil)
	entry := DefaultEntry("caller", "http://127.0.0.1:1")
	require.Empty(t, entry.Scopes)
	require.False(t, needsControl(entry))
	entry.Scopes = []string{"operator"}
	require.Error(t, r.Add(entry))
	entry.Scopes = []string{ScopePublish, ScopePublish}
	require.Error(t, r.Add(entry))
	entry.Scopes = []string{ScopePublish, ScopeOverlaySubmit, ScopeBroadcast, ScopePrivateRead, ScopeAdminRead, ScopeAdminWrite}
	require.NoError(t, r.Add(entry))
	require.True(t, needsControl(entry))
	entry.Scopes[0] = "changed"
	copy, _ := r.Get(entry.Name)
	require.Equal(t, ScopePublish, copy.Scopes[0])
	copy.Scopes[1] = "changed"
	require.Equal(t, ScopeOverlaySubmit, r.List()[0].Scopes[1])
	require.NoError(t, r.Load())
	require.Equal(t, ScopeOverlaySubmit, r.List()[0].Scopes[1])
}

func TestScopedRateBurstRefillAndIsolation(t *testing.T) {
	dir := t.TempDir()
	r := New(dir, nil)
	c := r.EnableControl(dir, ":65535")
	t.Cleanup(c.Close)
	entry := DefaultEntry("caller", "http://127.0.0.1:1")
	entry.Scopes = []string{ScopePublish}
	require.NoError(t, r.Add(entry))
	secret, found := r.secrets.Secret(entry.Name)
	require.True(t, found)
	c.SetScopedRoutes(func(*http.Request) ScopedRoute {
		return ScopedRoute{Pattern: "GET /test", Scope: ScopePublish, Serve: func(w http.ResponseWriter, _ *http.Request, _ ScopedGrant) {
			w.WriteHeader(http.StatusNoContent)
		}}
	})

	now := time.Now().Add(time.Hour) // Freeze refill for the real-time request below.
	for range 100 {
		require.True(t, c.allowScopedLocked(entry.Name, now, scopedRate, scopedBurst))
	}
	require.False(t, c.allowScopedLocked(entry.Name, now, scopedRate, scopedBurst))
	req := scopedTestRequest("http://localhost/test", entry.Name, secret, 1, nil)
	req.ContentLength = 1 // Rate admission must win over the zero body cap.
	rec := httptest.NewRecorder()
	c.serveScoped(rec, req)
	require.Equal(t, http.StatusTooManyRequests, rec.Code)
	require.Contains(t, rec.Body.String(), "ERR_SIDECAR_RATE")
	require.True(t, c.allowScopedLocked("other", now, scopedRate, scopedBurst))
	require.False(t, c.allowScopedLocked(entry.Name, now.Add(19*time.Millisecond), scopedRate, scopedBurst))
	require.True(t, c.allowScopedLocked(entry.Name, now.Add(20*time.Millisecond), scopedRate, scopedBurst))
	require.False(t, c.allowScopedLocked(entry.Name, now.Add(20*time.Millisecond), scopedRate, scopedBurst))
	now = now.Add(10 * time.Second)
	for range 100 {
		require.True(t, c.allowScopedLocked(entry.Name, now, scopedRate, scopedBurst))
	}
	require.False(t, c.allowScopedLocked(entry.Name, now, scopedRate, scopedBurst))
}
