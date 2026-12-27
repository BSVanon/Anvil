package main

import (
	"slices"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/storage"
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
// tm_uhrp (overlay.builtin_topics set without it) cannot admit an advert and
// does not list; an unset list hosts every built-in, as the engine reads it
// (v3engine addConfiguredTopics). publish_topics is applied at restart, so
// this is decided at boot.
func storageListsFiles(cfg *config.Config) bool {
	if cfg.Overlay.BuiltinTopics != nil && !slices.Contains(cfg.Overlay.BuiltinTopics, "tm_uhrp") {
		return false
	}
	if len(cfg.Overlay.PublishTopics) == 0 {
		return len(sanitizeNamedPeers(cfg.Overlay.NamedPeers)) == 0 && !cfg.Mesh.Unlisted
	}
	return slices.Contains(cfg.Overlay.PublishTopics, "tm_uhrp")
}

// storageAdvertisesFiles reports whether the storage host will actually mint
// UHRP adverts: the node lists its files (storageListsFiles) and the server
// can install the advertiser, as api.Server.SetStorage needs: a node wallet
// (identity.wif), the overlay submit path (overlay.enabled) and an HTTPS
// node.public_url. GET /admin/storage's listing is the same pair on the
// running node. The doctor's wallet, price and public_url rows read this.
func storageAdvertisesFiles(cfg *config.Config) bool {
	return storageListsFiles(cfg) && cfg.Identity.WIF != "" && cfg.Overlay.Enabled &&
		storage.ValidatePublicURL(cfg.Node.PublicURL) == nil
}
