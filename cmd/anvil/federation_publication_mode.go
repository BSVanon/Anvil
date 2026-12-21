package main

import "github.com/BSVanon/Anvil/internal/config"

func federationPublicationEnabled(cfg *config.Config, overlayReady, hasNamedPeers bool) bool {
	return overlayReady && cfg.Overlay.EnableGASPSync &&
		(hasNamedPeers || cfg.Node.PublicURL != "") &&
		(len(cfg.Overlay.PublishTopics) > 0 || (!hasNamedPeers && !cfg.Mesh.Unlisted))
}
