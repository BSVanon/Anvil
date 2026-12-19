package main

import (
	"context"

	"github.com/BSVanon/Anvil/internal/api"
	"github.com/BSVanon/Anvil/internal/sidecar"
)

func (rt *nodeRuntime) wireSidecars(srv *api.Server) {
	registry := sidecar.New(rt.cfg.Node.DataDir, rt.logger)
	control := registry.EnableControl(rt.cfg.Node.DataDir, rt.cfg.Node.APIListen)
	events := control.Journal()
	if rt.envStore != nil {
		rt.envStore.SetSidecarEvents(events.EnvelopeSubscribed, events.RecordEnvelope)
	}
	if rt.msgStore != nil {
		rt.msgStore.SetSidecarEvents(events.RecordMessage)
	}
	if rt.mpool != nil && rt.mpool.watcher != nil {
		rt.mpool.watcher.SetSidecarEvents(events.RecordWatch)
	}
	if rt.headerStore != nil {
		rt.headerStore.SetSidecarEvents(events.RecordTip, events.RecordReorg)
	}
	if rt.anvilStore != nil {
		rt.anvilStore.SetSidecarEvents(events.RecordOverlay)
	}
	srv.SetSidecarPaymentEvents(events)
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
		control.Close()
	})
}
