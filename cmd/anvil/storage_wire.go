package main

import (
	"log"

	"github.com/BSVanon/Anvil/internal/storage"
)

// openStorage opens the storage host's store at <data_dir>/storage when
// [storage] is enabled, or returns nil when it is off (the storage routes
// then answer ERR_STORAGE_DISABLED). The options are returned either way so
// the capacity read can report the settings. The store closes after the API
// server, which is registered later and so cleaned up first. A cap larger
// than the disk does not stop the node: uploads are refused at the floor,
// and the doctor warns.
func (rt *nodeRuntime) openStorage() (*storage.Store, storage.Options) {
	opts := storage.OptionsFromConfig(rt.cfg)
	if !opts.Enabled {
		return nil, opts
	}
	store, err := storage.Open(opts)
	if err != nil {
		log.Fatalf("storage: %v", err)
	}
	rt.addCleanup(func() { _ = store.Close() })
	return store, opts
}
