package main

import (
	"net/http"
	"testing"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/gateway"
	anvilgossip "github.com/BSVanon/Anvil/internal/gossip"
)

func TestGatewayTLSRouterAttachesMeshOnlyToHTTPSCopy(t *testing.T) {
	base := &gateway.Router{API: http.NotFoundHandler(), APIHost: "api.example.org"}
	manager := anvilgossip.NewManager(anvilgossip.ManagerConfig{})
	t.Cleanup(manager.Stop)
	cfg := &config.Config{}
	cfg.Gateway.HTTPSListen = ":443"

	httpsRouter := gatewayTLSRouter(cfg, base, manager)
	if httpsRouter == base {
		t.Fatal("HTTPS router must be a copy so the plain API listener stays unchanged")
	}
	if base.Mesh != nil {
		t.Fatal("plain API router unexpectedly gained a mesh handler")
	}
	if httpsRouter.Mesh == nil {
		t.Fatal("HTTPS router did not receive manager.MeshHandler()")
	}
	if httpsRouter.API == nil || httpsRouter.APIHost != base.APIHost {
		t.Fatal("HTTPS router copy did not preserve API routing")
	}
}

func TestGatewayTLSRouterRequiresListenerAndIdentity(t *testing.T) {
	base := &gateway.Router{API: http.NotFoundHandler(), APIHost: "api.example.org"}
	manager := anvilgossip.NewManager(anvilgossip.ManagerConfig{})
	t.Cleanup(manager.Stop)
	cfg := &config.Config{}
	if gatewayTLSRouter(cfg, base, manager).Mesh != nil {
		t.Fatal("mesh route attached without gateway.https_listen")
	}
	cfg.Gateway.HTTPSListen = ":443"
	if gatewayTLSRouter(cfg, base, nil).Mesh != nil {
		t.Fatal("mesh route attached without a usable identity manager")
	}
}
