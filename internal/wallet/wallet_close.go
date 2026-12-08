package wallet

import (
	"context"
	"time"
)

// storageStopTimeout bounds how long Close waits for the toolbox's event
// queue to drain after its background broadcaster workers have exited.
const storageStopTimeout = 5 * time.Second

// shutdown stops every background worker before the storage it writes to is
// closed: the waiting-transaction retry loop first, then the wallet, then the
// storage provider. A provider handed straight to the toolbox wallet is never
// stopped by the wallet's own Close, so its background broadcaster would keep
// posting and writing to the database after the node (or a test's temporary
// directory) is gone. Provider.Stop waits for those workers to return.
func (nw *NodeWallet) shutdown() {
	nw.stopReconcile() // the reconciler writes through the storage and its services
	if nw.retryStop != nil {
		nw.retryStop()
	}
	if nw.retryDone != nil {
		<-nw.retryDone
	}
	if nw.inner != nil {
		nw.inner.Close()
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
