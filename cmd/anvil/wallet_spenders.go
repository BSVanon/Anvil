package main

import (
	"github.com/BSVanon/Anvil/internal/api"
	"github.com/BSVanon/Anvil/internal/config"
	"github.com/bsv-blockchain/go-overlay-discovery-services/pkg/utils"
)

func walletSpenders(cfg *config.Config, storageHasFiles bool) []string {
	var spenders []string
	if cfg.Storage.Enabled || storageHasFiles {
		spenders = append(spenders, "storage adverts")
	}
	if federationPublicationEnabled(cfg, cfg.Overlay.Enabled, len(sanitizeNamedPeers(cfg.Overlay.NamedPeers)) > 0) &&
		(len(cfg.Overlay.PublishTopics) > 0 || utils.IsAdvertisableURI(cfg.Node.PublicURL)) {
		spenders = append(spenders, "SHIP/SLAP adverts")
	}
	return spenders
}

func registerWalletFundingHealth(srv *api.Server, spenders func() []string, outputCount func() int) {
	srv.RegisterHealthCheck("wallet", func() string {
		if outputCount() == 0 && len(spenders()) > 0 {
			return "wallet has zero spendable outputs — run POST /wallet/scan or fund the identity address"
		}
		return ""
	})
}
