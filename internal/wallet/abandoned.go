package wallet

import (
	"context"
	"time"

	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/defs"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/storage"
)

// walletAbandonedAbortDeadline bounds the startup abort of unsigned actions.
const walletAbandonedAbortDeadline = 30 * time.Second

// walletStorageOptions are the toolbox storage provider's options: the SQLite
// file and the BEEF verifier over the node's own headers (the check the gate
// runs first, beef_verify.go).
// WithDBConfig, not WithConfig, keeps the default fee model and commission.
func walletStorageOptions(walletDB string, services *AnvilServices) []storage.ProviderOption {
	return []storage.ProviderOption{
		storage.WithDBConfig(defs.Database{Engine: defs.DBTypeSQLite, SQLite: defs.SQLite{ConnectionString: walletDB}}),
		storage.WithBeefVerifier(storage.NewDefaultBeefVerifier(services)),
	}
}

// abortAbandonedActions aborts every unsigned action, the node's and an
// operator's, once, after the wallet opened and before its first scan or any
// action of the node (node_actions.go). The toolbox keeps the pending-sign
// state in memory, so no unsigned action can be signed after a restart; the
// abort fails each one and releases the outputs it reserved. Until it runs,
// and when it fails, the scanner tolerates the unsigned action
// (spent_outpoints.go), so a failure is logged and the wallet opens.
func (nw *NodeWallet) abortAbandonedActions() {
	ctx, cancel := context.WithTimeout(context.Background(), walletAbandonedAbortDeadline)
	defer cancel()
	if _, err := nw.AbortAllUnsignedActions(ctx); err != nil {
		nw.logger.Warn("the unsigned wallet actions were not aborted; the next start retries", "error", err)
	}
}
