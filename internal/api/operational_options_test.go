package api

import (
	"testing"
	"time"
)

func TestOperationalDurationsReachServer(t *testing.T) {
	s := NewServer(ServerConfig{SSEHeartbeat: 5 * time.Second, ProofRefreshInterval: 10 * time.Second})
	if s.sseHeartbeat != 5*time.Second || s.proofRefreshInterval != 10*time.Second {
		t.Fatalf("durations = %s, %s", s.sseHeartbeat, s.proofRefreshInterval)
	}
}
