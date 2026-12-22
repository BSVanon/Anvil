package wallet

import (
	"context"
	"time"
)

// storageStopTimeout bounds how long Close waits for the toolbox's event
// queue to drain after its background broadcaster workers have exited.
const storageStopTimeout = 5 * time.Second

// shutdown stops Anvil's wallet workers before closing storage. Anvil supplies
// the storage manager, so the toolbox wallet has no cleanup callback and
// Provider.Stop owns the broadcaster and database shutdown.
func (nw *NodeWallet) shutdown() {
	nw.stopReconcile() // the reconciler writes through the storage and its services
	if nw.retryStop != nil {
		nw.retryStop()
	}
	if nw.retryDone != nil {
		<-nw.retryDone
	}
	if nw.provider != nil {
		ctx, cancel := context.WithTimeout(context.Background(), storageStopTimeout)
		nw.provider.Stop(ctx)
		cancel()
	}
	if nw.invoiceDB != nil {
		_ = nw.invoiceDB.Close() // best-effort close on shutdown
	}
}
