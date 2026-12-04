package main

import (
	"log"
	"path/filepath"
	"time"

	"github.com/BSVanon/Anvil/internal/capbox"
)

// openQueues opens the capability box store at <data_dir>/capbox when
// [capbox] is enabled, or returns nil when it is off (the routes then answer
// ERR_QUEUES_DISABLED). The store closes after the API server, which is
// registered later and so cleaned up first.
func (rt *nodeRuntime) openQueues() *capbox.Store {
	c := rt.cfg.Capbox
	if !c.Enabled {
		return nil
	}
	store, err := capbox.Open(filepath.Join(rt.cfg.Node.DataDir, "capbox"), capbox.Options{
		RotationGrace:     time.Duration(c.RotationGraceSeconds) * time.Second,
		MaxBoxesPerOwner:  c.MaxBoxesPerOwner,
		OwnerMaxBytes:     c.OwnerMaxBytes,
		BoxRatePerMinute:  c.BoxRatePerMinute,
		BoxMaxMessages:    c.BoxMaxMessages,
		BoxMaxBytes:       c.BoxMaxBytes,
		DefaultMessageBox: c.DefaultMessageBox,

		PoolsPerOwner: c.PoolsPerOwner, PoolMaxItems: c.PoolMaxItems, PoolMaxItemBytes: c.PoolMaxItemBytes,
		PoolClaimsPerMinute: c.PoolClaimsPerMinute, PoolClaimsPerIPPerMinute: c.PoolClaimsPerIPPerMinute,
		PoolOwnerMaxBytes: c.PoolOwnerMaxBytes, PoolMaxStoreBytes: c.PoolMaxStoreBytes,
	})
	if err != nil {
		log.Fatalf("capability box store: %v", err)
	}
	rt.addCleanup(func() { _ = store.Close() })
	return store
}
