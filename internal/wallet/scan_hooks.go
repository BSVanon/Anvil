package wallet

import (
	"context"
	"sync"

	"github.com/BSVanon/Anvil/internal/netguard"
)

// scanHooks is the work the daemon registers to run after every auto-scan
// pass (OnScan): work that wants the scanner's cadence without a loop of its
// own, such as the payment gate's retry of BRC-105 records left behind.
type scanHooks struct {
	mu  sync.Mutex
	fns []func()
}

func (h *scanHooks) add(fn func()) {
	h.mu.Lock()
	h.fns = append(h.fns, fn)
	h.mu.Unlock()
}

// run calls every hook in order, one at a time; a hook bounds its own work.
func (h *scanHooks) run() {
	h.mu.Lock()
	fns := append([]func(){}, h.fns...)
	h.mu.Unlock()
	for _, fn := range fns {
		fn()
	}
}

// OnScan registers fn to run after every auto-scan pass: the one at boot and
// each tick (RunAutoScan). It runs whether or not the scan itself succeeded,
// so a failing upstream does not stop the registered work.
func (nw *NodeWallet) OnScan(fn func()) {
	if nw == nil || fn == nil {
		return
	}
	nw.scanHooks.add(fn)
}

// runScan is one auto-scan pass followed by the registered hooks.
func (nw *NodeWallet) runScan() {
	defer nw.reconcile.markScanned() // after the hooks: the reconciler waits for the first pass
	defer nw.scanHooks.run()
	result, err := nw.scanner.Scan(context.Background())
	if err != nil {
		nw.logger.Warn("auto-scan failed", "error_class", netguard.ErrorClass(err))
		return
	}
	if result.Internalized > 0 {
		nw.logger.Info("auto-scan: internalized new UTXOs",
			"found", result.UTXOsFound,
			"internalized", result.Internalized)
	}
}
