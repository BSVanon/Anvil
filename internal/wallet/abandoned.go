package wallet

import (
	"context"
	"net/url"
	"time"

	"github.com/BSVanon/Anvil/internal/netguard"
	"github.com/bsv-blockchain/go-sdk/transaction/chaintracker"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/defs"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/storage"
)

// walletAbandonedAbortDeadline bounds the startup abort of unsigned actions.
const walletAbandonedAbortDeadline = 30 * time.Second

// walletStorageOptions are the toolbox storage provider's options: the SQLite
// file and the BEEF verifier over the node's own headers (the check the gate
// runs first, beef_verify.go).
// WithDBConfig, not WithConfig, keeps the default fee model and commission.
//
// Two settings make concurrent writers queue instead of failing a payment with
// "database is locked":
//   - _txlock=immediate. The toolbox adds only _journal_mode=WAL and
//     _busy_timeout=5000 (pkg/internal/storage/database/dialectors.go:61-85),
//     so mattn/go-sqlite3 begins each transaction deferred (sqlite3.go:1390,
//     1460-1470). In WAL mode a deferred read-then-write whose snapshot went
//     stale fails at once with SQLITE_BUSY and the busy timeout does not apply;
//     the toolbox's own background broadcaster writes beside every action. A
//     BEGIN IMMEDIATE takes the write lock up front, so writers wait out the
//     busy timeout in turn. The toolbox keeps appending its pragmas, with "&"
//     after our "?".
//   - connection limits from defs.DefaultDBConfig(). Left unset the toolbox
//     applies zero (pkg/internal/storage/database/database.go:94-98), which
//     means unlimited open connections.
//
// The path is a file: URI with the path escaped, so a "?" or "#" in the data
// directory is not read as the query.
func walletStorageOptions(walletDB string, services chaintracker.ChainTracker) []storage.ProviderOption {
	return []storage.ProviderOption{
		storage.WithDBConfig(walletDatabaseConfig(walletDB)),
		storage.WithBeefVerifier(storage.NewDefaultBeefVerifier(services)),
	}
}

// walletDatabaseConfig is the SQLite configuration walletStorageOptions passes.
func walletDatabaseConfig(walletDB string) defs.Database {
	limits := defs.DefaultDBConfig()
	dsn := (&url.URL{Scheme: "file", Path: walletDB}).String() + "?_txlock=immediate"
	return defs.Database{
		Engine:                defs.DBTypeSQLite,
		SQLite:                defs.SQLite{ConnectionString: dsn},
		MaxOpenConnections:    limits.MaxOpenConnections,
		MaxIdleConnections:    limits.MaxIdleConnections,
		MaxConnectionIdleTime: limits.MaxConnectionIdleTime,
		MaxConnectionTime:     limits.MaxConnectionTime,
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
		nw.logger.Warn("the unsigned wallet actions were not aborted; the next start retries", "error_class", netguard.ErrorClass(err))
	}
}
