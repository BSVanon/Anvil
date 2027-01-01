package main

import (
	"context"
	"net"

	"github.com/BSVanon/Anvil/internal/overlay/overlayctx"
	"github.com/BSVanon/Anvil/internal/overlay/topics"

	"github.com/BSVanon/Anvil/internal/overlay/lookups"
	"github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/syndtr/goleveldb/leveldb"
)

func (rt *nodeRuntime) reconcileIdentityEvidence(store *storage.Storage, db *leveldb.DB) {
	service, err := lookups.NewIdentityLookupService(store, db)
	if err != nil {
		fatalError("identity lookup initialization failed. Check node.data_dir/overlay", err)
	}
	run := rt.runIdentityEvidencePass
	if run == nil {
		run = func(service *lookups.IdentityLookupService) error {
			return service.RunIdentityEvidencePass(context.Background())
		}
	}
	if err := run(service); err != nil {
		warnStartupError(rt.logger, "identity evidence pass failed", err)
	} else if service.IdentityEvidenceReady() {
		ctx, cancel := context.WithCancel(context.Background())
		service.RunIdentitySweeps(ctx)
		if err := service.RunIdentityConversion(ctx); err != nil {
			warnStartupError(rt.logger, "identity conversion pass failed", err)
		}
		done := service.StartIdentityCleanup(ctx)
		rt.addCleanup(func() {
			cancel()
			<-done
		})
	}
	rt.identityLookup = service
}

// startIdentityVerification waits for the API server's bound listener before
// running the pass and joins it before the overlay database is closed.
func (rt *nodeRuntime) startIdentityVerification(listening <-chan struct{}) {
	if rt.identityLookup == nil {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		select {
		case <-ctx.Done():
		case <-listening:
			rt.identityLookup.VerifyIdentityIndex(ctx, lookups.IdentityVerifyOptions{})
		}
	}()
	rt.addCleanup(func() {
		cancel()
		<-done
	})
}

func identityListenerReady(listening chan<- struct{}) func(net.Listener) context.Context {
	return func(net.Listener) context.Context {
		close(listening)
		return context.Background()
	}
}

type overlayLookupCompletion struct {
	store    overlayctx.CompletionClaims
	identity *lookups.IdentityLookupService
}

func (c overlayLookupCompletion) BeginCompletionClaim(names ...string) func() bool {
	claim := c.store.BeginCompletionClaim(names...)
	for _, name := range names {
		if name == topics.IdentityTopicName && c.identity != nil {
			ready := c.identity.BeginIdentityReadinessClaim()
			return func() bool { return claim() && ready() }
		}
	}
	return claim
}
