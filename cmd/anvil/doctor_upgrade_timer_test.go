package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"
)

func TestDoctorUpgradeAdviceOnCanceledTimerQuery(t *testing.T) {
	deps, release, _ := automaticTestDeps(t)
	migrateDoctorTestUpdatePolicy(t, deps)
	probe := release.Target.tag
	srv := serveDoctorUpgradeTest(t, deps, filepath.Join(deps.scope.Path, "data"), &probe)
	if waiting := automaticPolicyRun(nil, deps); waiting.Result != "waiting" {
		t.Fatalf("policy run = %+v, want waiting", waiting)
	}
	started, releaseStall := make(chan context.Context, 1), make(chan struct{})
	deps.timerState = func(ctx context.Context) (string, error) {
		started <- ctx
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-releaseStall:
			return "active", nil
		}
	}
	autoUpdateDepsProvider = func() autoUpdateDeps { return deps }
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r := httptest.NewRequest(http.MethodGet, "/admin/doctor", nil).WithContext(ctx)
	r.Header.Set("X-Anvil-Auth", "test-token")
	w, done := httptest.NewRecorder(), make(chan struct{})
	go func() {
		defer close(done)
		srv.Handler().ServeHTTP(w, r)
	}()
	defer func() {
		close(releaseStall)
		<-done
	}()
	select {
	case query := <-started:
		if deadline, ok := query.Deadline(); !ok || time.Until(deadline) > 5*time.Second {
			t.Errorf("timer query deadline = %v, want at most 5 seconds", deadline)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timer query did not start")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("operator doctor blocked after request cancellation")
	}
	var report map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &report); w.Code != http.StatusOK || err != nil {
		t.Fatalf("GET /admin/doctor = %d: %s (decode: %v)", w.Code, w.Body, err)
	}
	assertDoctorUpgradeRow(t, report, "run: sudo anvil upgrade", "warn", "check needs attention")
}
