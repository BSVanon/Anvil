package main

import (
	"context"

	"github.com/BSVanon/Anvil/internal/api"
	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/opsalert"
)

// buildOps creates the [ops] notifier from the loaded configuration. It reads
// the node's own doctor collection (the one GET /admin/doctor serves) through
// rt.srv, which is set before the notifier runs. It makes no request here.
func (rt *nodeRuntime) buildOps() {
	if rt.ops != nil || rt.cfg == nil {
		return
	}
	ops := rt.cfg.Ops
	rt.buildWatch()
	var options []opsalert.Option
	if rt.watch.store != nil {
		options = append(options, opsalert.WithDeliveryStore(rt.watch.store))
	}
	rt.ops = opsalert.New(opsalert.Config{
		EvalInterval: rt.opsTestEval,
		WebhookURL:   ops.AlertWebhookURL,
		NodeName:     rt.cfg.Node.Name,
		Label:        ops.AlertLabel,
	}, func(ctx context.Context) []doctor.Result {
		if rt.srv == nil {
			return nil
		}
		return rt.srv.DoctorResults(ctx)
	}, options...)
}

// opsDoctor reports the webhook row; nothing while no [ops] URL is set.
func (rt *nodeRuntime) opsDoctor() []doctor.Result { return rt.ops.DoctorResults() }

// wireOps starts the [ops] alert webhook once the API and every
// subsystem the doctor reads are wired. The URL is a secret and never enters
// a log record.
func (rt *nodeRuntime) wireOps() {
	rt.buildOps()
	if !rt.ops.Enabled() {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	rt.addCleanup(cancel)
	go rt.ops.Run(ctx)
}

// alertTestConfig gives POST /admin/alerts/test a sender for each notification
// target the running node has set: the webhook through the notifier, the ping
// and fail URLs through the heartbeat. A target that is not set has no sender.
func (rt *nodeRuntime) alertTestConfig() api.AlertTestConfig {
	var test api.AlertTestConfig
	if rt.cfg == nil {
		return test
	}
	rt.buildOps()
	if rt.ops.Enabled() {
		test.Webhook = rt.ops.SendTest
	}
	heartbeat := rt.heartbeatConfig()
	if heartbeat.PingURL != "" {
		test.Ping = func(ctx context.Context) string {
			return opsalert.ResultCode(heartbeat.Probe(ctx, heartbeat.PingURL))
		}
	}
	if heartbeat.FailURL != "" {
		test.Fail = func(ctx context.Context) string {
			return opsalert.ResultCode(heartbeat.ProbeFail(ctx))
		}
	}
	return test
}
