package api

import (
	"context"
	"time"

	"github.com/BSVanon/Anvil/internal/content"
	"github.com/BSVanon/Anvil/internal/gateway"
	"github.com/BSVanon/Anvil/internal/sitesfile"
)

// ContentServer exposes the node's shared on-chain content server — its
// existing fetch, txid check and cache (internal/content.Server) — so the
// gateway mechanism (internal/gateway, wired in cmd/anvil) serves a custom
// domain's inscriptions from the exact same warm cache /content/ already
// uses, rather than a second, cold one.
func (s *Server) ContentServer() *content.Server { return s.contentServer }

// SetGatewayStats registers a callback whose returned counters are merged
// into GET /stats under "gateway" when non-nil.
// aggregate gateway counters (internal/gateway) surface through, without
// this package depending on internal/gateway. Call at most once; the last
// call wins. A nil or empty-map result omits the "gateway" field entirely
// (e.g. gateway mode off).
func (s *Server) SetGatewayStats(fn func() map[string]int64) { s.gatewayStatsFn = fn }

// siteScopeReporter is the small gateway seam used by the operator scope
// report. Keeping it as an interface leaves gateway mode optional.
type siteScopeReporter interface {
	ScopeReport(context.Context, sitesfile.Entry, time.Duration) (gateway.ScopeReport, error)
}

// SetGatewayScopeReporter makes the live gateway scope reporter available to
// the admin route. A nil reporter leaves the route present but unavailable.
func (s *Server) SetGatewayScopeReporter(reporter siteScopeReporter) {
	s.gatewayScopeReporter = reporter
}

// SetGatewayScopeReportWait sets the bounded wait for an in-progress shared
// scan. It is primarily a test seam; production wiring keeps the default.
func (s *Server) SetGatewayScopeReportWait(wait time.Duration) { s.scopeReportWait = wait }
