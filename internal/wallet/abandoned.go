package wallet

import (
	"context"
	"time"

	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/defs"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/storage"
)

// walletAbandonedAbortDeadline bounds the startup abort of the node's own
// unsigned actions.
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

// abortAbandonedActions aborts the node's own unsigned actions once, after the
// wallet opened and before its first scan or any action of the node
// (node_actions.go): an action a stop left between CreateAction and
// SignAction is failed and the outputs it reserved are spendable again. An
// action an operator created through /wallet/create-action is never aborted
// here; the operator aborts it. Until the abort runs, and when it fails, the
// scanner tolerates the unsigned action (spent_outpoints.go), so a failure is
// logged and the wallet opens.
func (nw *NodeWallet) abortAbandonedActions() {
	ctx, cancel := context.WithTimeout(context.Background(), walletAbandonedAbortDeadline)
	defer cancel()
	if _, err := nw.AbortNodeUnsignedActions(ctx); err != nil {
		nw.logger.Warn("the node's unsigned wallet actions were not aborted; the next start retries", "error", err)
	}
}
