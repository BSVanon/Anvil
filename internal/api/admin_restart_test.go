package api

import (
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestAdminRestartAnswersAcceptedThenRequestsGracefulExit(t *testing.T) {
	restarted := make(chan struct{}, 1)
	srv := NewServer(ServerConfig{AuthToken: "token", Admin: AdminConfig{Restart: func() { restarted <- struct{}{} }}})
	recorder := tokenAdminRequest(srv, http.MethodPost, "/admin/restart", "token", "")
	if recorder.Code != http.StatusAccepted || !srv.admin.restartPending.Load() {
		t.Fatalf("restart response = %d %s, pending %v", recorder.Code, recorder.Body.String(), srv.admin.restartPending.Load())
	}
	select {
	case <-restarted:
	case <-time.After(time.Second):
		t.Fatal("restart callback was not invoked after the response")
	}
}

func TestConcurrentAdminRestartsScheduleOneCallback(t *testing.T) {
	var callbacks atomic.Int32
	srv := NewServer(ServerConfig{AuthToken: "token", Admin: AdminConfig{Restart: func() { callbacks.Add(1) }}})
	const count = 32
	var wait sync.WaitGroup
	errors := make(chan string, count)
	for i := 0; i < count; i++ {
		wait.Add(1)
		go func() {
			defer wait.Done()
			response := tokenAdminRequest(srv, http.MethodPost, "/admin/restart", "token", "")
			if response.Code != http.StatusAccepted || !strings.Contains(response.Body.String(), `"restart_pending":true`) {
				errors <- response.Body.String()
			}
		}()
	}
	wait.Wait()
	close(errors)
	for message := range errors {
		t.Errorf("restart response missing pending state: %s", message)
	}
	time.Sleep(100 * time.Millisecond)
	if got := callbacks.Load(); got != 1 {
		t.Fatalf("restart callbacks = %d, want 1", got)
	}
}
