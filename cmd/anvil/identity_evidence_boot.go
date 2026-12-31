package main

import (
	"context"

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
	}
	rt.identityLookup = service
}
