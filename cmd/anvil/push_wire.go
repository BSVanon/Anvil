package main

import (
	"log"
	"log/slog"
	"path/filepath"
	"time"

	"github.com/BSVanon/Anvil/internal/netguard"
	"github.com/BSVanon/Anvil/internal/push"
)

// openPush opens the web push store at <data_dir>/push (the node's VAPID key
// and the subscriptions) and starts the hub when [push] is enabled, or returns
// nil when it is off (the device routes then answer ERR_PUSH_DISABLED). It is
// registered before the API server, so it closes after it. A store that cannot
// be opened or created logs one line and leaves push off.
func (rt *nodeRuntime) openPush() *push.Hub {
	c := rt.cfg.Push
	if !c.Enabled {
		return nil
	}
	store, err := push.Open(filepath.Join(rt.cfg.Node.DataDir, "push"), push.Limits{
		MaxPerOwner: c.MaxDevicesPerOwner,
		MaxTotal:    c.MaxSubscriptions,
	})
	if err != nil {
		// Push is optional: a store that cannot be opened turns it off, it
		// never takes the node down. The error names no key or endpoint.
		warnStartupError(slog.Default(), "web push is off: the push store could not be opened", err)
		return nil
	}
	subject := push.SubjectClaim(rt.cfg.Node.Contact, rt.cfg.Node.PublicURL)
	hub := push.NewHub(store, push.Options{
		Window:  time.Duration(c.CoalesceSeconds) * time.Second,
		Subject: func() string { return subject },
		Logger:  rt.logger,
	})
	rt.addCleanup(func() {
		if err := hub.Close(); err != nil {
			log.Printf("web push store: %s", netguard.ErrorClass(err))
		}
	})
	return hub
}
