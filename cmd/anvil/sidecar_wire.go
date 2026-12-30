package main

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/BSVanon/Anvil/internal/api"
	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/sidecar"
	hoststorage "github.com/BSVanon/Anvil/internal/storage"
)

func (rt *nodeRuntime) initSidecars() {
	rt.sidecars = sidecar.New(rt.cfg.Node.DataDir, rt.logger)
}

func (rt *nodeRuntime) loadSidecars() {
	if rt.sidecars == nil {
		rt.initSidecars()
	}
	registry := rt.sidecars
	catalog := sidecar.BindingCatalog{
		LookupServices: make(map[string]bool), AdmissionTopics: make(map[string]bool),
	}
	for _, entry := range rt.declaredBoot.Loaded {
		catalog.LookupServices[entry.Service] = true
		catalog.AdmissionTopics[entry.Manager] = true
	}
	registry.SetBindingCatalog(catalog)
	if err := registry.Load(); errors.Is(err, sidecar.ErrSavedDecisionBindings) {
		fatalError("sidecar saved decision bindings unavailable. Check node.data_dir", err)
	}
}

// applyEventLimits gives the journal the sidecar.events_* keys before any
// grant starts it.
func applyEventLimits(journal *sidecar.Journal, limits config.SidecarConfig) {
	journal.SetEventLimits(uint64(limits.EventsMax), time.Duration(limits.EventsRetentionDays)*24*time.Hour, limits.EventsQueue)
}

func (rt *nodeRuntime) prepareSidecars(srv *api.Server) func() {
	if rt.sidecars == nil {
		rt.loadSidecars()
	}
	registry := rt.sidecars
	control := registry.EnableControl(rt.cfg.Node.DataDir, rt.cfg.Node.APIListen)
	var canonicalLimit, legacyLimit int64
	if rt.v3Handlers != nil {
		canonicalLimit = rt.v3Handlers.MaxBodyBytes
	}
	if rt.legacyShim != nil {
		legacyLimit = rt.legacyShim.MaxBodyBytes
	}
	events := control.Journal()
	applyEventLimits(events, rt.cfg.Sidecar)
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
	if rt.hostStore != nil {
		rt.hostStore.SetSidecarEvents(hoststorage.EventHooks{
			Stored: events.RecordStorageStored, Renewed: events.RecordStorageRenewed, Expired: events.RecordStorageExpired,
		})
	}
	srv.SetSidecarPaymentEvents(events)
	srv.SetSidecars(registry)
	return func() {
		srv.SetSidecarControl(control, canonicalLimit, legacyLimit)
		registry.ActivateControl()
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			defer close(done)
			var workers sync.WaitGroup
			defer workers.Wait()
			if rt.gossipMgr != nil {
				workers.Go(func() { registry.RunEnvelopeRecovery(ctx, rt.gossipMgr.RecoverEnvelopeTopic) })
				workers.Go(func() { rt.gossipMgr.RunEnvelopeReconnects(ctx) })
			} else {
				workers.Go(func() { registry.RunEnvelopeRecovery(ctx, func(string) {}) })
			}
			registry.Run(ctx)
		}()
		rt.addCleanup(func() {
			cancel()
			<-done
			control.Close()
		})
	}
}
