package main

import (
	"context"
	"crypto/tls"
	"errors"
	"log"
	"net"
	"net/http"
	"time"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/gossip"
	"github.com/BSVanon/Anvil/internal/logaddr"
)

// startMeshNetworking owns the long-running socket loops and returns the
// heartbeat source for the currently verified/configured advertised URL.
func startMeshNetworking(ctx context.Context, cfg *config.Config, manager *gossip.Manager, listener net.Listener) func() string {
	if manager == nil {
		return func() string { return "" }
	}
	for _, seed := range cfg.Mesh.Seeds {
		go manager.ConnectSeedWithReconnect(ctx, seed, 30*time.Second)
	}
	classDials := 0
	for _, class := range cfg.Mesh.Classes {
		for _, configuredPeer := range class.Peers {
			identity, endpoint, err := config.ParseMeshClassPeer(configuredPeer)
			if err != nil || endpoint == "" {
				continue
			}
			classDials++
			go manager.ConnectClassPeerWithReconnect(ctx, identity, endpoint, 30*time.Second)
		}
	}
	if len(cfg.Mesh.Seeds) > 0 {
		log.Printf("anvil mesh: connecting to %d seed peers (auto-reconnect enabled)", len(cfg.Mesh.Seeds))
	}
	if classDials > 0 {
		log.Printf("anvil mesh: connecting to %d class peers (auto-reconnect enabled)", classDials)
	}

	startMeshListener(cfg, manager, listener)
	go manager.RunPeerExchange(ctx)
	manager.StartPeerExchangeAdvertiser(ctx, gossip.PeerAdvertiseConfig{
		ExplicitURL: cfg.Mesh.AdvertiseURL,
		PublicURL:   cfg.Node.PublicURL,
		Listen:      cfg.Node.Listen,
		TLS:         cfg.API.TLSCert != "" && cfg.API.TLSKey != "",
	})
	return manager.PeerExchangeAdvertisedURL
}

func reserveMeshListener(listen string) (net.Listener, error) {
	if listen == "" {
		return nil, nil
	}
	return net.Listen("tcp", listen)
}

func startMeshListener(cfg *config.Config, manager *gossip.Manager, listener net.Listener) {
	if listener == nil {
		return
	}
	go func() {
		handler := manager.MeshHandler()
		server := &http.Server{
			Addr:              cfg.Node.Listen,
			Handler:           handler,
			ErrorLog:          logaddr.ErrorLog(),
			ReadHeaderTimeout: 10 * time.Second,
		}
		if cfg.API.TLSCert != "" && cfg.API.TLSKey != "" {
			log.Printf("mesh listener (wss, TLS)")
			server.TLSConfig = &tls.Config{MinVersion: tls.VersionTLS12}
			if err := server.ServeTLS(listener, cfg.API.TLSCert, cfg.API.TLSKey); err != nil && !errors.Is(err, net.ErrClosed) {
				fatalError("mesh TLS listener failed. Check node.listen, api.tls_cert and api.tls_key", err)
			}
			return
		}
		log.Printf("mesh listener (ws, no TLS — dev only)")
		if err := server.Serve(listener); err != nil && !errors.Is(err, net.ErrClosed) {
			fatalError("mesh listener failed. Check node.listen", err)
		}
	}()
}
