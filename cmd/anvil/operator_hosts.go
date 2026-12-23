package main

import (
	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/netguard"
)

// operatorOverlayHosts lists the overlay hosts the operator named: the closed
// network's named peers and the SHIP and SLAP trackers. They are the only hosts
// the overlay engine's http.DefaultClient reaches as Trusted hosts; every other
// host it calls, a tracker's answer or a peer's advertisement, is a host
// learned from the network and is reached as a Public client reaches it.
func operatorOverlayHosts(cfg *config.Config) []string {
	hosts := append([]string(nil), sanitizeNamedPeers(cfg.Overlay.NamedPeers)...)
	hosts = append(hosts, cfg.Overlay.SHIPTrackers...)
	return append(hosts, cfg.Overlay.SLAPTrackers...)
}

// applyOperatorOverlayHosts hands the operator's overlay hosts to netguard.
func applyOperatorOverlayHosts(cfg *config.Config) {
	netguard.SetOperatorHosts(operatorOverlayHosts(cfg))
}
