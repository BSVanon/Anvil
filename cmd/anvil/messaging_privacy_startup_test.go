package main

import (
	"os"
	"strings"
	"testing"
)

func TestPrivateHomePolicyIsInstalledBeforeMeshStarts(t *testing.T) {
	text := daemonStartupSource(t)
	reconcile := strings.Index(text, "buildStartupMessagingPolicy(cfg")
	install := strings.Index(text, "applyGossipMessagingPolicy(gossipMgr")
	reserveMesh := strings.Index(text, "reserveMeshListener(cfg.Node.Listen)")
	startMesh := strings.Index(text, "startMeshNetworking(context.Background()")
	if reconcile < 0 || install < 0 || reserveMesh < 0 || startMesh < 0 {
		t.Fatal("private-home or mesh startup call is missing")
	}
	if reconcile > install || install > reserveMesh || reserveMesh > startMesh {
		t.Fatal("private-home policy is installed after mesh traffic can begin")
	}

	meshSource, err := os.ReadFile("mesh_runtime.go")
	if err != nil {
		t.Fatal(err)
	}
	meshText := string(meshSource)
	if !strings.Contains(meshText, "ConnectSeedWithReconnect(ctx") ||
		!strings.Contains(meshText, "startMeshListener(cfg, manager, listener)") {
		t.Fatal("mesh startup no longer owns both seed and listener startup")
	}
}
