package main

import (
	"strings"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/gossip"
	"github.com/BSVanon/Anvil/internal/push"
	"github.com/BSVanon/Anvil/internal/storage"
)

// publicURLPublishers names, as doctor field values, the paths that carry
// node.public_url beyond this node's own answers, as the configuration turns
// them on: the on-chain SHIP/SLAP adverts (shipSlapAdvertsOn), the on-chain
// UHRP file adverts (storage on and storageListsFiles), the public mesh view
// (GET /mesh/nodes and heartbeats carry it only while the node publishes its
// topology: not unlisted, mesh not closed), peer-exchange records derived
// from it, and the web push subject sent to push services when node.contact
// gives none. The answers to a caller of this node (storage, /app redirects,
// payment channel terms) are not publication and are not named. Both the CLI
// row and the structured gateway.public_url row read this one list.
func publicURLPublishers(cfg *config.Config) []string {
	if cfg.Node.PublicURL == "" {
		return nil
	}
	var on []string
	if shipSlapAdvertsOn(cfg) {
		on = append(on, "ship_slap_adverts")
	}
	if cfg.Storage.Enabled && cfg.Overlay.Enabled && storageListsFiles(cfg) && storage.ValidatePublicURL(cfg.Node.PublicURL) == nil {
		on = append(on, "uhrp_file_adverts")
	}
	publicMesh := !cfg.Mesh.Unlisted && !gossip.ConfiguredMeshClosed(cfg.Mesh.Closed, cfg.Mesh.AllowedPeers)
	if publicMesh {
		on = append(on, "public_mesh_view")
	}
	if publicMesh && cfg.Mesh.PeerExchange && cfg.Mesh.AdvertiseURL == "" {
		on = append(on, "peer_exchange")
	}
	if cfg.Push.Enabled && push.SubjectClaim(cfg.Node.Contact, "") == "" && push.SubjectClaim("", cfg.Node.PublicURL) != "" {
		on = append(on, "push_subject")
	}
	return on
}

var publicURLPublisherWords = map[string]string{
	"ship_slap_adverts": "SHIP/SLAP adverts",
	"uhrp_file_adverts": "UHRP file adverts",
	"public_mesh_view":  "the public /mesh/nodes view and heartbeats",
	"peer_exchange":     "peer-exchange records",
	"push_subject":      "the web push subject",
}

// publicURLPublisherText is the CLI wording for publicURLPublishers.
func publicURLPublisherText(publishers []string) string {
	words := make([]string, len(publishers))
	for i, id := range publishers {
		words[i] = publicURLPublisherWords[id]
	}
	return strings.Join(words, ", ")
}
