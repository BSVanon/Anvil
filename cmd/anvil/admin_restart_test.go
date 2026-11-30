package main

import "testing"

func TestAdminRestartUsesGracefulShutdownAndExit75(t *testing.T) {
	runtime := &nodeRuntime{restartCh: make(chan struct{}, 1)}
	runtime.requestRestart()
	if !runtime.waitForShutdown() {
		t.Fatal("restart request followed the signal shutdown result")
	}
	if daemonRestartExitCode != 75 {
		t.Fatalf("restart exit code = %d, want 75", daemonRestartExitCode)
	}
}
