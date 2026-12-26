package main

import (
	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/gossip"
	"github.com/BSVanon/Anvil/internal/push"
	"github.com/BSVanon/Anvil/internal/storage"
)

// publicURLPublishers names the paths that carry node.public_url beyond this
// node's own answers, as the configuration turns them on: the on-chain
// SHIP/SLAP adverts (shipSlapAdvertsOn), the on-chain UHRP file adverts
// (storage on and storageListsFiles), the public mesh view (GET /mesh/nodes
// and heartbeats carry it only while the node publishes its topology: not
// unlisted, mesh not closed), peer-exchange records derived from it, and the
// web push subject sent to push services when node.contact gives none. The
// answers to a caller of this node (storage, /app redirects, payment channel
// terms) are not publication and are not named.
func publicURLPublishers(cfg *config.Config) []string {
	if cfg.Node.PublicURL == "" {
		return nil
	}
	var on []string
	if shipSlapAdvertsOn(cfg) {
		on = append(on, "SHIP/SLAP adverts")
	}
	if cfg.Storage.Enabled && cfg.Overlay.Enabled && storageListsFiles(cfg) && storage.ValidatePublicURL(cfg.Node.PublicURL) == nil {
		on = append(on, "UHRP file adverts")
	}
	publicMesh := !cfg.Mesh.Unlisted && !gossip.ConfiguredMeshClosed(cfg.Mesh.Closed, cfg.Mesh.AllowedPeers)
	if publicMesh {
		on = append(on, "the public /mesh/nodes view and heartbeats")
	}
	if publicMesh && cfg.Mesh.PeerExchange && cfg.Mesh.AdvertiseURL == "" {
		on = append(on, "peer-exchange records")
	}
	if cfg.Push.Enabled && push.SubjectClaim(cfg.Node.Contact, "") == "" && push.SubjectClaim("", cfg.Node.PublicURL) != "" {
		on = append(on, "the web push subject")
	}
	return on
}
