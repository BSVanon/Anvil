package main

import (
	"slices"

	"github.com/BSVanon/Anvil/internal/config"
)

func federationPublicationEnabled(cfg *config.Config, overlayReady, hasNamedPeers bool) bool {
	return overlayReady && cfg.Overlay.EnableGASPSync &&
		(hasNamedPeers || cfg.Node.PublicURL != "") &&
		(len(cfg.Overlay.PublishTopics) > 0 || (!hasNamedPeers && !cfg.Mesh.Unlisted))
}

// storageListsFiles reports whether the storage host lists its files: mints a
// UHRP advert naming node.public_url for each one. It does exactly while the
// node publishes the UHRP topic: overlay.publish_topics names tm_uhrp, or it
// is empty and the node is public (no overlay.named_peers, mesh.unlisted
// false), whatever overlay.enable_gasp_sync says. A node that does not host
// tm_uhrp (overlay.builtin_topics without it) cannot admit an advert and does
// not list. publish_topics is applied at restart, so this is decided at boot.
func storageListsFiles(cfg *config.Config) bool {
	if !slices.Contains(cfg.Overlay.BuiltinTopics, "tm_uhrp") {
		return false
	}
	if len(cfg.Overlay.PublishTopics) == 0 {
		return len(sanitizeNamedPeers(cfg.Overlay.NamedPeers)) == 0 && !cfg.Mesh.Unlisted
	}
	return slices.Contains(cfg.Overlay.PublishTopics, "tm_uhrp")
}
