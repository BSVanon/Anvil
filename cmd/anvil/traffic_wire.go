package main

import (
	"context"
	"log"
	"log/slog"

	"github.com/BSVanon/Anvil/internal/api"
	"github.com/BSVanon/Anvil/internal/counters"
	"github.com/BSVanon/Anvil/internal/netguard"
)

// wireTraffic opens the persistent traffic counters in the data dir, starts
// their once-a-minute flush and flushes them a last time at a clean stop. A
// counter database that cannot be opened is not fatal: the counters run in
// memory for this boot, as the spend-watch counters do.
func (rt *nodeRuntime) wireTraffic() api.TrafficConfig {
	if err := counters.Default.Open(rt.cfg.Node.DataDir); err != nil {
		warnStartupError(slog.Default(), "traffic counters: counting in memory for this run", err)
	} else {
		ctx, cancel := context.WithCancel(context.Background())
		counters.Default.Start(ctx)
		rt.addCleanup(func() {
			cancel()
			if err := counters.Default.Close(); err != nil {
				log.Printf("traffic counters: final flush: %s", netguard.ErrorClass(err))
			}
		})
	}
	return api.TrafficConfig{Registry: counters.Default, Public: rt.cfg.Stats.PublicTraffic}
}
