package main

import (
	"context"
	"strconv"
	"strings"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/content"
	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/gateway"
	"github.com/BSVanon/Anvil/internal/ordtrack"
	"github.com/BSVanon/Anvil/internal/sitewatch"
)

// Allow room around the file for its transaction and inscription envelope.
const watchTxOverhead = 64 << 10

func watchSiteConfig(site config.WatchSiteConfig) sitewatch.SiteConfig {
	cfg := sitewatch.SiteConfig{Origin: site.Origin, Subjects: []sitewatch.Subject{
		{ID: doctor.WatchSiteConfigID, Key: doctor.AlertKey("site", site.Name)},
	}}
	for _, addr := range site.Addrs {
		cfg.Subjects = append(cfg.Subjects, sitewatch.Subject{
			ID: doctor.WatchSiteBytesID, Key: doctor.AlertKey("site_gateway", site.Name+"\x00"+addr),
		})
	}
	return cfg
}

func (rt *nodeRuntime) wireWatchExpected(cfg *sitewatch.RunnerConfig, tracker *ordtrack.Tracker) {
	if tracker != nil {
		cfg.ReadLink = tracker.WatchedLinkAt
	}
	cfg.ReadContent = rt.watchReadWithin(gateway.SiteMapMaxBytes)
	cfg.ReadConfig = rt.watchReadWithin(gateway.SiteConfigMaxBytes)
}

func (rt *nodeRuntime) watchReadWithin(maxBytes int) sitewatch.ReadContent {
	return func(ctx context.Context, outpoint string) ([]byte, string, error) {
		if rt.srv == nil || rt.srv.ContentServer() == nil {
			return nil, "", content.ErrNoVersion
		}
		txid, index, _ := strings.Cut(outpoint, "_")
		vout, err := strconv.Atoi(index)
		if err != nil {
			return nil, "", content.ErrNoVersion
		}
		body, kind, err := rt.srv.ContentServer().InscriptionWithin(ctx, txid, vout, int64(maxBytes+watchTxOverhead))
		if len(body) > maxBytes {
			return nil, "", content.ErrInscriptionTooLarge
		}
		return body, kind, err
	}
}
