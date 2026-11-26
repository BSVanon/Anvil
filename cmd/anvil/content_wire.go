package main

import (
	"context"
	"log/slog"
	"slices"

	"github.com/BSVanon/Anvil/internal/api"
	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/content"
	"github.com/BSVanon/Anvil/internal/gateway"
	"github.com/BSVanon/Anvil/internal/ordtrack"
)

// wireContentServe installs [content] serve on srv's content server. It
// runs before the API's listeners start, so no request is ever answered
// under another mode.
//
//   - "all", or "" (a config built without config.Load): nothing is
//     installed or started, and /content answers exactly as before.
//   - "off": every API /content request is refused.
//   - "scoped": the content index starts, until ctx ends, over [content]
//     allow_origins then track_origins, with versions from tracker when the
//     node tracks versions; a gateway's policyFollower adds its sites'
//     origins (followSet). The index is returned for that.
//   - anything else, which config.Load refuses: logged, and treated as
//     "off".
func wireContentServe(ctx context.Context, cfg *config.Config, srv *api.Server, logger *slog.Logger, tracker *ordtrack.Tracker) *gateway.ScopeIndex {
	cs := srv.ContentServer()
	switch cfg.Content.Serve {
	case "", config.ContentServeAll:
		return nil
	case config.ContentServeScoped:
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
	index := gateway.NewScopeIndex(gateway.ScopeIndexConfig{Content: cs, Versions: versions, Logger: logger})
	index.SetOrigins(append(slices.Clone(cfg.Content.AllowOrigins), cfg.Content.TrackOrigins...))
	cs.SetServePolicy(content.ServeScoped, index)
	go index.Run(ctx)
	logger.Info("content serving scoped", "allow_origins", len(cfg.Content.AllowOrigins),
		"track_origins", len(cfg.Content.TrackOrigins), "tx_folder", cfg.Content.TxFolder != "", "gateway", cfg.Gateway.Enabled)
	return index
}

// followSet is what a gateway's policyFollower does with each set of
// origins it reads ([content] track_origins, then its policy's): the
// tracker tracks them and the content index, on a scoped node, covers them
// after [content] allow_origins. Either may be nil.
func followSet(tracker *ordtrack.Tracker, index *gateway.ScopeIndex, allow []string) func([]string) {
	return func(origins []string) {
		if tracker != nil {
			tracker.SetTracked(origins)
		}
		if index != nil {
			index.SetOrigins(append(slices.Clone(allow), origins...))
		}
	}
}
