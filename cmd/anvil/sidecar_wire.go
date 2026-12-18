package main

import (
	"context"

	"github.com/BSVanon/Anvil/internal/api"
	"github.com/BSVanon/Anvil/internal/sidecar"
)

func (rt *nodeRuntime) wireSidecars(srv *api.Server) {
	registry := sidecar.New(rt.cfg.Node.DataDir, rt.logger)
	_ = registry.Load() // The registry reports load failures once by code.
	srv.SetSidecars(registry)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		registry.Run(ctx)
	}()
	rt.addCleanup(func() {
		cancel()
		<-done
	})
}
