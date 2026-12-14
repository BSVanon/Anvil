package api

import (
	"context"
	"log/slog"
	"slices"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/content"
	"github.com/BSVanon/Anvil/internal/gateway"
	"github.com/BSVanon/Anvil/internal/ordtrack"
)

// WireContentServe installs [content] serve before the API listener starts.
// It returns the scoped index so gateway wiring can add its own origins.
func (s *Server) WireContentServe(ctx context.Context, cfg *config.Config, logger *slog.Logger, tracker *ordtrack.Tracker) *gateway.ScopeIndex {
	cs := s.ContentServer()
	s.siteMapIndexResolver = nil
	switch cfg.Content.Serve {
	case "", config.ContentServeAll:
		s.siteMapIndexResolver = gateway.NewSiteMapIndexResolver(cs)
		return nil
	case config.ContentServeScoped:
		s.siteMapIndexResolver = gateway.NewSiteMapIndexResolver(cs)
	case config.ContentServeOff:
		cs.SetServePolicy(content.ServeOff, nil)
		logger.Info("content serving off: the API's /content routes serve nothing")
		return nil
	default:
		cs.SetServePolicy(content.ServeOff, nil)
		logger.Error("unknown [content] serve value: serving no content", "serve", cfg.Content.Serve)
		return nil
	}
	var versions gateway.Versions = gateway.DefaultVersions{}
	if tracker != nil { // never a typed nil in the interface
		versions = tracker
	}
	index := gateway.NewScopeIndex(gateway.ScopeIndexConfig{Content: cs, Versions: versions, Logger: logger,
		MaxOrigins: cfg.Gateway.IndexMaxOrigins, MaxOutpoints: cfg.Gateway.IndexMaxOutpoints, PollInterval: cfg.Gateway.IndexPollIntervalDuration(),
		ScopeScanTimeout: cfg.Gateway.ScopeScanTimeoutDuration(), ScopeRetryTTL: cfg.Gateway.ScopeRetryTTLDuration(),
		ScopeLimits:  gateway.ScopeLimits{MaxDepth: cfg.Gateway.ScopeMaxDepth, MaxOutpoints: cfg.Gateway.ScopeMaxOutpoints, MaxBytes: cfg.Gateway.ScopeMaxBytes},
		RootExpander: gateway.SiteMapRootExpander})
	index.SetOrigins(append(slices.Clone(cfg.Content.AllowOrigins), cfg.Content.TrackOrigins...))
	cs.SetServePolicy(content.ServeScoped, index)
	go index.Run(ctx)
	logger.Info("content serving scoped", "allow_origins", len(cfg.Content.AllowOrigins),
		"track_origins", len(cfg.Content.TrackOrigins), "tx_folder", cfg.Content.TxFolder != "", "gateway", cfg.Gateway.Enabled)
	return index
}
