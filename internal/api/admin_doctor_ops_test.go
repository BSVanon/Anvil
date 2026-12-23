package api

import (
	"context"
	"sync"
	"testing"

	"github.com/BSVanon/Anvil/internal/doctor"
)

// Concurrent collections (the operator route and the [ops] timers) must not
// share the configured secrets or local-result slices. Run under -race.
func TestConcurrentDoctorCollectionsDoNotShareConfiguredSlices(t *testing.T) {
	known := make([]string, 1, 16) // spare capacity: an append in place would be shared
	known[0] = "configured-secret"
	local := make([]doctor.Result, 0, 16)
	srv := NewServer(ServerConfig{AuthToken: "token", Admin: AdminConfig{
		Doctor: doctor.Inputs{Configured: true, KnownSecrets: known, LocalResults: local},
		OpsDoctor: func() []doctor.Result {
			return []doctor.Result{{ID: doctor.OpsAlertWebhookID, Status: doctor.StatusOK, Fields: map[string]any{"state": doctor.OpsStateOK}}}
		},
	}})
	t.Cleanup(srv.Close)
	var wait sync.WaitGroup
	for i := 0; i < 8; i++ {
		wait.Add(1)
		go func() {
			defer wait.Done()
			rows := srv.DoctorResults(context.Background())
			found := false
			for _, row := range rows {
				found = found || row.ID == doctor.OpsAlertWebhookID
			}
			if !found {
				t.Error("the ops row is missing from the full doctor collection")
			}
		}()
	}
	wait.Wait()
	if len(known) != 1 || len(local) != 0 {
		t.Fatal("a collection changed the configured slices")
	}
	scoped, _ := srv.collectAdminDoctor(context.Background(), true)
	for _, row := range scoped.Results {
		if row.ID == doctor.OpsAlertWebhookID {
			t.Fatal("a scoped call saw an [ops] row")
		}
	}
}
