package main

import (
	"bytes"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/BSVanon/Anvil/internal/config"
)

// The start-up update check honours upgrade.discovery: chain makes no hosted
// request; hosted and hosted_then_chain make exactly one and log when behind.
func TestStartupUpdateCheckHonoursDiscovery(t *testing.T) {
	for _, tc := range []struct {
		discovery string
		requests  int32
	}{
		{config.UpgradeDiscoveryChain, 0},
		{config.UpgradeDiscoveryHosted, 1},
		{config.UpgradeDiscoveryHostedThenChain, 1},
	} {
		t.Run(tc.discovery, func(t *testing.T) {
			var seen atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				seen.Add(1)
				_, _ = w.Write([]byte(`{"tag_name":"v999.0.0"}`))
			}))
			defer server.Close()
			var logs bytes.Buffer
			logger := slog.New(slog.NewTextHandler(&logs, nil))

			runStartupUpdateCheck(logger, tc.discovery, server.URL, server.Client())

			if got := seen.Load(); got != tc.requests {
				t.Fatalf("discovery %q: %d hosted requests, want %d", tc.discovery, got, tc.requests)
			}
			if logged := strings.Contains(logs.String(), "update available"); logged != (tc.requests == 1) {
				t.Fatalf("discovery %q: update-available logged = %v, logs %q", tc.discovery, logged, logs.String())
			}
		})
	}
}
