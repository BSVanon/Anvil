package wallet

import (
	"context"
	"time"

	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/defs"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/storage"
)

// walletAbandonedActionAgeSeconds is how old an unsigned action must be before
// the startup abort fails it (the toolbox default, five minutes): long enough
// for a sweep or a withdrawal still between CreateAction and SignAction in
// this process to finish.
var walletAbandonedActionAgeSeconds = defs.DefaultFailAbandoned().MinTransactionAgeSeconds

// walletAbandonedAbortDeadline bounds the startup abort (the toolbox walks at
// most ten pages of a thousand rows).
const walletAbandonedAbortDeadline = 30 * time.Second

// walletStorageOptions are the toolbox storage provider's options: the SQLite
// file, the BEEF verifier over the node's own headers (the check the gate runs
// first, beef_verify.go), and the abandoned-action age the startup abort uses.
// WithDBConfig, not WithConfig, keeps the default fee model and commission.
func walletStorageOptions(walletDB string, services *AnvilServices) []storage.ProviderOption {
	return []storage.ProviderOption{
		storage.WithDBConfig(defs.Database{Engine: defs.DBTypeSQLite, SQLite: defs.SQLite{ConnectionString: walletDB}}),
		storage.WithBeefVerifier(storage.NewDefaultBeefVerifier(services)),
		storage.WithFailAbandoned(defs.FailAbandoned{MinTransactionAgeSeconds: walletAbandonedActionAgeSeconds}),
	}
}

// abortAbandonedActions runs the toolbox's abort of abandoned actions once,
// after the wallet opened and before its first scan: an action a stop left
// between CreateAction and SignAction (status unsigned, no raw transaction) is
// failed and the outputs it reserved are spendable again. The toolbox selects
// only actions in status unsigned, and unprocessed ones whose known
// transaction is still unprocessed (go-wallet-toolbox repo/transactions.go
// FindTransactionIDsForAbort); no sent transaction (sending, unproven,
// completed) is touched. Until the abort runs, and when it fails, the scanner
// tolerates the unsigned action (spent_outpoints.go), so a failure is logged
// and the wallet opens.
func (nw *NodeWallet) abortAbandonedActions() {
	ctx, cancel := context.WithTimeout(context.Background(), walletAbandonedAbortDeadline)
	defer cancel()
	if err := nw.provider.AbortAbandoned(ctx); err != nil {
		nw.logger.Warn("abandoned wallet actions were not aborted; the next start retries", "error", err)
	}
}
