package main

import (
	"context"
	"log/slog"
	"sync/atomic"

	"github.com/BSVanon/Anvil/internal/api"
	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/ordtrack"
	"github.com/BSVanon/Anvil/internal/sitewatch"
)

type watchRuntime struct {
	store  *sitewatch.Store
	runner atomic.Pointer[sitewatch.Runner]
}

func watchedOrigins(ops config.OpsConfig) []string {
	var origins []string
	for _, site := range ops.WatchSites {
		if site.Origin != "" {
			origins = append(origins, site.Origin)
		}
	}
	return origins
}

func (rt *nodeRuntime) buildWatch() {
	if len(rt.cfg.Ops.WatchSites) == 0 {
		return
	}
	ops := rt.cfg.Ops
	cfg := sitewatch.Config{Sites: make(map[string]sitewatch.SiteConfig), Hold: ops.WatchVersionHoldDuration(),
		Alerting: ops.AlertWebhookURL != ""}
	for _, site := range ops.WatchSites {
		if site.Origin != "" {
			cfg.Sites[site.Name] = watchSiteConfig(site)
		}
	}
	if len(cfg.Sites) == 0 {
		return
	}
	store, err := sitewatch.Open(rt.cfg.Node.DataDir, cfg)
	if err != nil {
		logger := rt.logger
		if logger == nil {
			logger = slog.Default()
		}
		logger.Warn("sitewatch state_unavailable")
		return
	}
	rt.watch.store = store
}

func (rt *nodeRuntime) wireWatch(tracker *ordtrack.Tracker) {
	if rt.watch.store == nil {
		return
	}
	cfg := sitewatch.RunnerConfig{Interval: rt.cfg.Ops.WatchIntervalDuration(),
		Logger: rt.logger, Deliver: rt.ops.EvaluateCurrent}
	if tracker != nil {
		cfg.Resolve = tracker.ResolveWatchedVersionAt
	}
	rt.wireWatchExpected(&cfg, tracker)
	runner := sitewatch.NewRunner(rt.watch.store, cfg)
	rt.watch.runner.Store(runner)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	rt.addCleanup(func() { cancel(); <-done })
	go func() {
		defer close(done)
		runner.Run(ctx)
	}()
}

func (rt *nodeRuntime) watchDoctor() []doctor.Result {
	if runner := rt.watch.runner.Load(); runner != nil {
		return runner.DoctorResults()
	}
	return nil
}

func (rt *nodeRuntime) adminWatch() api.AdminWatch {
	if runner := rt.watch.runner.Load(); runner != nil {
		return runner
	}
	return nil
}
