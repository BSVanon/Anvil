package main

import (
	"errors"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/health"
)

func TestHeartbeatUsesSharedOverlaySelfTest(t *testing.T) {
	health.Default.Reset()
	t.Cleanup(health.Default.Reset)
	runtime := &nodeRuntime{}
	if !runtime.overlayHealthy() {
		t.Fatal("empty overlay self-test state is unhealthy")
	}
	for i := 0; i < health.SelfTestFailureThreshold; i++ {
		health.Default.RecordLookupError("tm_test", errors.New("fixture"))
	}
	if runtime.overlayHealthy() {
		t.Fatal("heartbeat ignored the overlay self-test failure used by status and doctor")
	}
}
