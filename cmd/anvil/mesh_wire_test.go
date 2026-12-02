package main

import (
	"testing"

	"github.com/BSVanon/Anvil/internal/config"
)

func TestConfiguredPeerClassesCopiesSendPolicy(t *testing.T) {
	source := []config.MeshClassConfig{{
		Name: "feed", Peers: []string{"0231600bb272175e990e1639cba5c8f0a8e8c820c7c1b446d2301b0950957f9f66"},
		ReceiveTopics: []string{"app:receive:"}, SendTopics: []string{"app:"},
		SendDenyTopics: []string{"app:private:"}, Exposure: "public", RatePerSec: 5, RateBurst: 50,
	}}
	classes := configuredPeerClasses(source)
	if len(classes) != 1 {
		t.Fatalf("classes = %d, want 1", len(classes))
	}
	class := classes[0]
	if len(class.SendTopics) != 1 || class.SendTopics[0] != "app:" || len(class.SendDenyTopics) != 1 || class.SendDenyTopics[0] != "app:private:" || class.Exposure != "public" {
		t.Fatalf("runtime class send policy = %+v", class)
	}
	source[0].SendTopics[0] = "changed:"
	source[0].SendDenyTopics[0] = "changed:"
	if class.SendTopics[0] != "app:" || class.SendDenyTopics[0] != "app:private:" {
		t.Fatalf("runtime class aliases config: %+v", class)
	}
}

func TestMeshRuntimeWantedForGatewayWithoutPlaintextListener(t *testing.T) {
	cfg := &config.Config{}
	cfg.Node.Listen = ""
	cfg.Gateway.Enabled = true
	if !meshRuntimeWanted(cfg) {
		t.Fatal("gateway TLS mesh route must keep the mesh manager running when node.listen is empty")
	}
}
