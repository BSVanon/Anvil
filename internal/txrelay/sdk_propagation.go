package txrelay

import (
	"context"
	"sync"
	"time"

	"github.com/BSVanon/Anvil/internal/errclass"
)

const (
	sdkPropagationQueueSize = 256
	sdkPropagationWorkers   = 8
)

type sdkPropagationJob struct {
	adapter *SDKBroadcaster
	wire    []byte
	bound   time.Duration
}

var (
	sdkPropagationOnce  sync.Once
	sdkPropagationQueue = make(chan sdkPropagationJob, sdkPropagationQueueSize)
)

func startSDKPropagationWorkers() {
	sdkPropagationOnce.Do(func() {
		for range sdkPropagationWorkers {
			go func() {
				for job := range sdkPropagationQueue {
					job.run()
				}
			}()
		}
	})
}

func (a *SDKBroadcaster) enqueuePropagation(wire []byte) {
	startSDKPropagationWorkers()
	bound := (Options{}).normalized().WalkTimeout
	if a != nil && a.inner != nil && a.inner.arc != nil {
		bound = a.inner.arc.opts.WalkTimeout
	}
	job := sdkPropagationJob{
		adapter: a,
		wire:    append([]byte(nil), wire...),
		bound:   bound,
	}
	select {
	case sdkPropagationQueue <- job:
	default:
		count := a.skipped.Add(1)
		now := time.Now().Unix()
		last := a.lastSkipLog.Load()
		if (last == 0 || now-last >= 60) && a.lastSkipLog.CompareAndSwap(last, now) && a.logger != nil {
			a.logger.Warn("external propagation queue full; transaction remains locally admitted",
				"skipped", count)
		}
	}
}

func (job sdkPropagationJob) run() {
	ctx, cancel := context.WithTimeout(context.Background(), job.bound)
	defer cancel()
	arcResult, arcErr := job.adapter.inner.BroadcastToARCContext(ctx, job.wire)
	if arcErr != nil {
		if job.adapter.logger != nil {
			job.adapter.logger.Warn("ARC propagation failed (admission unaffected)",
				"error_class", errclass.ErrorClass(arcErr))
		}
		return
	}
	if arcResult != nil && !arcResult.Accepted && job.adapter.logger != nil {
		message := "ARC propagation not final (admission unaffected)"
		if arcResult.Status == "REJECTED" {
			message = "ARC rejected tx (admission unaffected)"
		}
		job.adapter.logger.Warn(message, "reason", arcPropagationLogReason(arcResult))
	}
}

func arcPropagationLogReason(result *BroadcastResult) string {
	switch result.Status {
	case "REJECTED":
		return "ARC rejected transaction"
	case "DOUBLE_SPEND_ATTEMPTED":
		return "ARC reported a double spend attempt"
	}
	switch result.submitFailureReason {
	case arcSubmitFailed:
		return arcSubmitFailed
	case arcTransportFailed:
		return arcTransportFailed
	default:
		return "ARC propagation pending"
	}
}
