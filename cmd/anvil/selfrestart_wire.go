package main

import (
	"context"
	"time"

	"github.com/BSVanon/Anvil/internal/api"
)

// settingsSelfRestartEvery is how often the daemon asks whether it is time to
// restart itself for node.settings_restart_hour. The check is cheap unless the
// configured UTC hour has begun and saved settings wait.
const settingsSelfRestartEvery = time.Minute

// runSettingsSelfRestart drives the self-restart rule until done closes.
func runSettingsSelfRestart(srv *api.Server, done <-chan struct{}) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		<-done
		cancel()
	}()
	ticker := time.NewTicker(settingsSelfRestartEvery)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			srv.SelfRestartTick(ctx)
		case <-done:
			return
		}
	}
}

// upgradeInProgress reports whether a root upgrade (manual or scheduled) holds
// the upgrade lock. The daemon cannot take that lock, so it reads who holds it.
func upgradeInProgress() bool {
	return upgradeLockHeld(productionAutoUpdatePaths.lockPath, "/proc/locks")
}
