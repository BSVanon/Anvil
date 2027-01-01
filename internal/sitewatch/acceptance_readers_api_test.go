package sitewatch_test

import (
	"path/filepath"
	"testing"

	"github.com/BSVanon/Anvil/internal/api"
	"github.com/BSVanon/Anvil/internal/headers"
	"github.com/BSVanon/Anvil/internal/sitewatch"
)

func TestWatchAcceptanceReaderInterleavings(t *testing.T) {
	sitewatch.RunWatchAcceptanceReaderInterleavings(t, func(t *testing.T, r *sitewatch.Runner) sitewatch.AcceptanceWatchDoctorServer {
		t.Helper()
		store, err := headers.NewTestStore(filepath.Join(t.TempDir(), "headers"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = store.Close() })
		srv := api.NewServer(api.ServerConfig{AuthToken: "test-token", HeaderStore: store,
			Admin: api.AdminConfig{WatchDoctor: r.DoctorResults}})
		t.Cleanup(srv.Close)
		return srv
	})
}
