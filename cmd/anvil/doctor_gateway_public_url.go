package main

import (
	"strings"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/gossip"
	"github.com/BSVanon/Anvil/internal/push"
)

// publicURLPublishers names, as doctor field values, the paths that carry
// node.public_url beyond this node's own answers, as the configuration turns
// them on: the on-chain SHIP/SLAP adverts (shipSlapAdvertsOn), the on-chain
// UHRP file adverts (storage on and storageListsFiles), the public mesh view
// (GET /mesh/nodes and heartbeats carry it only while the node publishes its
// topology: not unlisted, mesh not closed), peer-exchange records derived
// from it, and the web push subject sent to push services when node.contact
// gives none. The answers to a caller of this node (storage, /app redirects,
// payment channel terms) are not publication and are not named.
//
// unchosen is what the gateway.public_url rows warn about: on a node meant to
// be closed (overlay.named_peers set, mesh.unlisted or mesh.closed), the
// publishers its configuration did not choose (the mesh view, peer exchange,
// the push subject). The on-chain adverts on such a node come only from
// overlay.publish_topics, an explicit choice; on a public node every
// publisher is the intended default, so nothing is unchosen. Both the CLI row
// and the structured row read this one decision.
func publicURLPublishers(cfg *config.Config) (on, unchosen []string) {
	if cfg.Node.PublicURL == "" {
		return nil, nil
	}
	closedIntent := len(sanitizeNamedPeers(cfg.Overlay.NamedPeers)) > 0 || cfg.Mesh.Unlisted || cfg.Mesh.Closed
	add := func(id string, chosen bool) {
		on = append(on, id)
		if closedIntent && !chosen {
			unchosen = append(unchosen, id)
		}
	}
	if shipSlapAdvertsOn(cfg) {
		add("ship_slap_adverts", true)
	}
	if cfg.Storage.Enabled && storageAdvertisesFiles(cfg) {
		add("uhrp_file_adverts", true)
	}
	publicMesh := !cfg.Mesh.Unlisted && !gossip.ConfiguredMeshClosed(cfg.Mesh.Closed, cfg.Mesh.AllowedPeers)
	if publicMesh {
		add("public_mesh_view", false)
	}
	if publicMesh && cfg.Mesh.PeerExchange && cfg.Mesh.AdvertiseURL == "" {
		add("peer_exchange", false)
	}
	if cfg.Push.Enabled && push.SubjectClaim(cfg.Node.Contact, "") == "" && push.SubjectClaim("", cfg.Node.PublicURL) != "" {
		add("push_subject", false)
	}
	return on, unchosen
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
