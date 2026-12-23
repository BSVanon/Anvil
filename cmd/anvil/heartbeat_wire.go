package main

import (
	"bytes"
	"context"
	"syscall"
	"time"

	"github.com/BSVanon/Anvil/internal/goodneighbour"
	"github.com/BSVanon/Anvil/internal/overlay/health"
	"github.com/libsv/go-p2p/wire"
)

// wireHeartbeat starts the optional monitor only after every subsystem it
// checks has been wired. Endpoint URLs deliberately never enter a log record.
func (rt *nodeRuntime) wireHeartbeat() {
	if rt.cfg == nil || rt.cfg.Monitor.PingURL == "" {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	rt.addCleanup(cancel)
	go rt.heartbeatConfig().Run(ctx)
}

// heartbeatConfig is the running node's monitor heartbeat. The test route
// (POST /admin/alerts/test) sends through the same value, so a test uses the
// heartbeat's own client and health function.
func (rt *nodeRuntime) heartbeatConfig() goodneighbour.Heartbeat {
	return goodneighbour.Heartbeat{
		PingURL:  rt.cfg.Monitor.PingURL,
		FailURL:  rt.cfg.Monitor.FailURL,
		Interval: rt.cfg.Monitor.PingIntervalDuration(),
		Healthy:  rt.heartbeatHealthy,
		Client:   rt.heartbeat.client,
	}
}

func (rt *nodeRuntime) heartbeatHealthy() bool {
	if rt.goodNeighbour == nil || rt.goodNeighbour.Tripped() || !rt.headersHealthy() || !rt.overlayHealthy() {
		return false
	}
	free := freeBytes
	if rt.heartbeat.freeBytes != nil {
		free = rt.heartbeat.freeBytes
	}
	available, ok := free(rt.cfg.Node.DataDir)
	return ok && available >= uint64(rt.cfg.Monitor.DiskFloorBytes)
}

func (rt *nodeRuntime) headersHealthy() bool {
	if rt.heartbeat.headersHealthy != nil {
		return rt.heartbeat.headersHealthy()
	}
	if rt.syncer == nil || rt.headerStore == nil {
		return false
	}
	stats := rt.syncer.Stats()
	last, err := time.Parse(time.RFC3339, stats.LastSuccessAt)
	if err != nil || stats.LastTip != rt.headerStore.Tip() {
		return false
	}
	raw, err := rt.headerStore.HeaderAtHeight(rt.headerStore.Tip())
	if err != nil {
		return false
	}
	var header wire.BlockHeader
	if err := header.Deserialize(bytes.NewReader(raw)); err != nil {
		return false
	}
	return goodneighbour.HeadersHealthy(last, true, header.Timestamp, time.Now(), 30*time.Minute)
}

func (rt *nodeRuntime) overlayHealthy() bool {
	return health.Default.Snapshot().SelfTestOK
}

func freeBytes(path string) (uint64, bool) {
	var fs syscall.Statfs_t
	if err := syscall.Statfs(path, &fs); err != nil {
		return 0, false
	}
	return fs.Bavail * uint64(fs.Bsize), true
}
