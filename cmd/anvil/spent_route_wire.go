package main

import (
	"log/slog"
	"net/http"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/spendwatch"
)

type spentRouteWiring struct {
	checker    *spendwatch.Watcher
	ratePerMin int
}

// newSpentRouteWiring builds the route-only watcher and carries the route's
// rate setting with it. The watcher deliberately has no Run loop and shares
// the process-wide provider gates and verifier.
func newSpentRouteWiring(cfg config.SpentConfig, spends *spendVerification, logger *slog.Logger) spentRouteWiring {
	watchCfg := spentWatchOptions(cfg, logger)
	if spends != nil {
		watchCfg.Verifier = spends.verify
		watchCfg.Providers = spends.providers
		watchCfg.Source = spends.checkSource
	}
	return spentRouteWiring{checker: spendwatch.New(watchCfg), ratePerMin: cfg.RatePerMin}
}

func spentWatchOptions(cfg config.SpentConfig, logger *slog.Logger) spendwatch.Config {
	return spendwatch.Config{UnspentTTL: cfg.UnspentTTLDuration(), UnconfirmedTTL: cfg.UnconfirmedTTLDuration(), RequestGap: cfg.RequestGapDuration(), BackoffMax: cfg.BackoffMaxDuration(), HTTPClient: &http.Client{Timeout: cfg.RequestTimeoutDuration()}, Logger: logger}
}
