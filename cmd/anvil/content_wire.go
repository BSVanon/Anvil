package main

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/BSVanon/Anvil/internal/api"
	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/gateway"
	"github.com/BSVanon/Anvil/internal/netguard"
	"github.com/BSVanon/Anvil/internal/ordtrack"
	"github.com/BSVanon/Anvil/internal/sitesfile"
	"github.com/BSVanon/Anvil/internal/txsource"
)

// wireContentServe keeps the daemon's content wiring in one shared API
// implementation, which also lets API contract tests exercise that path.
func wireContentServe(ctx context.Context, cfg *config.Config, srv *api.Server, logger *slog.Logger, tracker *ordtrack.Tracker) *gateway.ScopeIndex {
	ensureContentFolder(cfg, logger)
	return srv.WireContentServe(ctx, cfg, logger, tracker)
}

func contentOperationalOptions(cfg config.ContentConfig) (cacheTTL, fetchTimeout time.Duration) {
	return cfg.CacheTTLDuration(), cfg.FetchTimeoutDuration()
}

// ensureContentFolder creates only the configured folder that is within the
// daemon's data directory. A failed setup leaves the reader harmlessly empty.
func ensureContentFolder(cfg *config.Config, logger *slog.Logger) {
	if cfg.Content.TxFolder != "" && cfg.Node.DataDir != "" {
		if err := txsource.EnsureFolder(cfg.Content.TxFolder, cfg.Node.DataDir); err != nil {
			logger.Error("content transaction folder setup failed", "error_class", netguard.ErrorClass(err))
		}
	}
}

// contentScopeAnyWarning reports the precedence a [gateway] content_scope =
// "any" gives over a narrowed [content] serve: whatever serve says, every
// site entries names still answers any outpoint (internal/gateway/site.go's
// scopeAny skips the scope check entirely). Empty when serve is not
// narrowing anything ("" or "all"), content_scope is not "any", or there are
// no sites yet to name. Shared by gatewayHandler (the startup warning) and
// doctorGatewayChecksWithAPI (the detailed warning), so both warn under
// the same condition.
func contentScopeAnyWarning(serve, contentScope string, entries []sitesfile.Entry) string {
	if serve == "" || serve == config.ContentServeAll {
		return ""
	}
	if contentScope != "any" || len(entries) == 0 {
		return ""
	}
	names := make([]string, len(entries))
	for i, e := range entries {
		names[i] = e.Value
	}
	return fmt.Sprintf(`[content] serve=%q is narrowed, but [gateway] content_scope="any" still serves any outpoint on %s, whatever serve says`, serve, strings.Join(names, ", "))
}

// followSet is what a gateway's policyFollower does with each set of
// origins it reads ([content] track_origins, then its policy's): the
// tracker tracks them and the content index, on a scoped node, covers them
// after [content] allow_origins. Either may be nil.
func followSet(tracker *ordtrack.Tracker, index *gateway.ScopeIndex, allow []string, watch ...func() []string) func([]string) {
	return func(origins []string) {
		if tracker != nil {
			if len(watch) != 0 {
				tracker.SetTrackedWithQuiet(origins, watch[0]())
			} else {
				tracker.SetTracked(origins)
			}
		}
		if index != nil {
			index.SetOrigins(append(slices.Clone(allow), origins...))
		}
	}
}
