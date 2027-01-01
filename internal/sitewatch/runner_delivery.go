package sitewatch

import (
	"context"

	"github.com/BSVanon/Anvil/internal/doctor"
)

func (r *Runner) deliverUnwritten(ctx context.Context, prior Version) {
	if r.cfg.Deliver == nil {
		return
	}
	for _, current := range r.view.Load().versions {
		if current.Name == prior.Name && current.Epoch != prior.Epoch &&
			(current.State == New || current.State == Reset) &&
			(current.Code == "state_unwritten" || current.Code == "delivery_unwritten") {
			r.queueDelivery(current.Name, ctx)
			return
		}
	}
}

func (r *Runner) queueDelivery(name string, ctx context.Context) {
	r.deliveryMu.Lock()
	defer r.deliveryMu.Unlock()
	if r.deliveryDone == nil {
		r.deliveries = make(map[string]context.Context)
		r.deliveryDone = make(chan struct{})
		go r.drainDeliveries()
	}
	r.deliveries[name] = ctx
}

// Only one worker drains the queue, with one pending delivery per site.
// The notifier runs with the parent context, beyond the pass deadline.
func (r *Runner) drainDeliveries() {
	for {
		r.deliveryMu.Lock()
		if len(r.deliveries) == 0 {
			close(r.deliveryDone)
			r.deliveryDone = nil
			r.deliveryMu.Unlock()
			return
		}
		var name string
		var ctx context.Context
		for site, parent := range r.deliveries {
			name, ctx = site, parent
			delete(r.deliveries, site)
			break
		}
		r.deliveryMu.Unlock()
		if ctx.Err() == nil {
			r.cfg.Deliver(ctx, func() doctor.Result {
				for _, current := range r.rowSnapshot() {
					if current.Name == name {
						return versionRow(current)
					}
				}
				return doctor.Result{}
			})
		}
	}
}

func (r *Runner) waitForDelivery() {
	r.deliveryMu.Lock()
	done := r.deliveryDone
	r.deliveryMu.Unlock()
	if done != nil {
		<-done
	}
}
