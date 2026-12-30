package wallet

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/BSVanon/Anvil/internal/headers"
	"github.com/BSVanon/Anvil/internal/netguard"
	"github.com/BSVanon/Anvil/internal/spv"
	anvilstore "github.com/BSVanon/Anvil/internal/store"
	"github.com/BSVanon/Anvil/internal/txrelay"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	sdk "github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/storage"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wallet"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/opt"
)

// invoiceSyncWrite forces fsync on invoice store writes so invoice records
// survive unclean shutdowns. Low volume (one write per invoice creation),
// so the performance cost is negligible.
var invoiceSyncWrite = &opt.WriteOptions{Sync: true}

const walletStorageInitializationTimeout = 10 * time.Second

// Invoice is the stored state for a created invoice, keyed by ID.
type Invoice struct {
	DerivationVersion int    `json:"derivation_version,omitempty"`
	ID                string `json:"id"`
	Address           string `json:"address"`
	PublicKey         string `json:"public_key"`
	Description       string `json:"description"`
	Counterparty      string `json:"counterparty"`
	Protocol          string `json:"protocol"`
	KeyID             string `json:"key_id"`
}

// NodeWallet wraps go-wallet-toolbox's Wallet with Anvil's infrastructure.
type NodeWallet struct {
	inner     *wallet.Wallet
	services  *AnvilServices
	storage   waitingTransactionSender
	provider  *storage.Provider // stopped on Close so its background broadcaster ends first
	validator *spv.Validator
	scanner   *Scanner // UTXO scanner for external payment discovery
	logger    *slog.Logger
	retryStop context.CancelFunc
	retryDone chan struct{}
	closeOnce sync.Once
	pots      *potsLock      // every pot change: gate insertions, scanner, Withdraw (pots_lock.go)
	scanHooks scanHooks      // work registered to run after each scan pass (scan_hooks.go)
	reconcile *nodeReconcile // the wallet reconciler (reconcile_wallet.go)
	// summarySource replaces the toolbox storage for GET /wallet/summary; nil
	// in production (summary.go).
	summarySource summaryStore

	advertFunding          advertFundingGuard
	advertRecoveryServices wdk.Services // only set by the offline wallet opener
	advertVerdictsOnce     sync.Once
	advertVerdicts         *reconcileVerdictCache
	internalizeMu          sync.Mutex
	depositMu              sync.Mutex
	depositPath            string
	depositAmountLogged    bool

	invoiceDB *leveldb.DB // persistent invoice storage
	invoiceMu sync.RWMutex
	nextID    int // monotonic invoice counter, recovered from DB on startup

	paymentScripts *PaymentScriptStore
}

// New creates a new NodeWallet from a WIF key, backed by SQLite storage
// and connected to Anvil's header store for SPV verification.
// arcClient may be nil if ARC is not configured (scanner will be disabled).
func New(
	wif string,
	dataDir string,
	headerStore *headers.Store,
	proofStore *spv.ProofStore,
	broadcaster *txrelay.Broadcaster,
	arcClient *txrelay.ARCClient,
	logger *slog.Logger,
	migrationStarted ...func(string) error,
) (*NodeWallet, error) {
	if logger == nil {
		logger = slog.Default()
	}
	if arcClient == nil {
		logger.Warn("node wallet has no transaction broadcaster configured; sends will remain waiting until one is configured")
	}
	// The services and the toolbox storage log through a handler that counts
	// the reconciler's per-transaction lines instead of passing them on at
	// info level (reconcile_log.go); every other line passes unchanged.
	reconcile := newNodeReconcile()
	services := NewAnvilServices(headerStore, proofStore, broadcaster, newReconcileLogger(logger, reconcile.lines))
	services.walletStore = new(atomic.Pointer[storage.Provider])

	walletDB := dataDir + "/wallet.db"
	needsInitialization, err := walletDatabaseNeedsInitialization(walletDB)
	if err != nil {
		return nil, fmt.Errorf("inspect wallet storage: %w", err)
	}
	// The toolbox storage provider over SQLite (options in abandoned.go).
	storageOptions := append(walletStorageOptions(walletDB, services),
		storage.WithLogger(newReconcileLogger(slog.Default(), reconcile.lines)))
	storageProvider, err := storage.NewGORMProvider(walletNetwork(), services, storageOptions...)
	if err != nil {
		return nil, fmt.Errorf("create wallet storage: %w", err)
	}
	if err := registerVerdictWriteCheck(storageProvider); err != nil {
		return nil, err
	}
	if err := registerAdvertFundingFilter(storageProvider.Database.DB); err != nil {
		return nil, err
	}
	if err := registerReconcileMutationHooks(storageProvider, reconcile); err != nil {
		return nil, fmt.Errorf("watch wallet storage mutations: %w", err)
	}

	// Derive identity key from WIF for storage migration
	identityKey, err := ec.PrivateKeyFromWif(wif)
	if err != nil {
		return nil, fmt.Errorf("parse identity WIF: %w", err)
	}
	storageIdentityKey := hex.EncodeToString(identityKey.PubKey().Compressed())
	reconcile.settledPath = dataDir + "/" + reconcileSettledFilename
	reconcile.identityKey = storageIdentityKey
	reconcile.restarting = !needsInitialization

	migrationVersion, err := prepareWalletMigrationVersion(
		dataDir, needsInitialization, logger, debug.ReadBuildInfo, migrationStarted,
	)
	if err != nil {
		return nil, err
	}

	// Migrate the storage schema (creates tables + saves settings).
	// This must happen before wallet.New so that MakeAvailable succeeds.
	if err := migrateWalletStorage(func() error {
		_, err := storageProvider.Migrate(context.Background(), "anvil", storageIdentityKey)
		return err
	}, migrationVersion); err != nil {
		return nil, err
	}
	services.walletStore.Store(storageProvider)

	storageManager := &initializingWalletStorage{
		WalletStorage: storage.NewWalletStorageManager(storageIdentityKey, logger, storageProvider),
	}
	w, err := wallet.New(
		walletNetwork(),
		wallet.WIF(wif),
		storageProvider,
		wallet.WithServices(services),
		wallet.WithLogger(logger),
		wallet.WithStorageManager(storageManager),
	)
	if err != nil {
		return nil, fmt.Errorf("create wallet: %w", err)
	}

	// Open persistent invoice store
	invoiceDB, err := anvilstore.OpenWithRecover(dataDir+"/invoices", nil)
	if err != nil {
		return nil, fmt.Errorf("open invoice store: %w", err)
	}

	// Recover next invoice ID from existing keys
	maxID := 0
	iter := invoiceDB.NewIterator(nil, nil)
	for iter.Next() {
		if id, err := strconv.Atoi(string(iter.Key())); err == nil && id > maxID {
			maxID = id
		}
	}
	iter.Release()

	validator := spv.NewValidator(headerStore)
	paymentScripts := newPaymentScriptStore(invoiceDB)

	nodeWallet := &NodeWallet{
		inner:          w,
		services:       services,
		storage:        storageProvider,
		provider:       storageProvider,
		validator:      validator,
		depositPath:    filepath.Join(dataDir, depositFilename),
		pots:           newPotsLock(),
		logger:         logger,
		invoiceDB:      invoiceDB,
		nextID:         maxID,
		paymentScripts: paymentScripts,
		reconcile:      reconcile,
	}
	storageManager.node = nodeWallet
	// Create UTXO scanner if ARC is available (needed for merkle proofs).
	if arcClient != nil {
		defaultOutputs := providerDefaultOutputStore{provider: storageProvider, identityKey: storageIdentityKey}
		nodeWallet.scanner = NewScanner(nodeWallet.internalizingWallet(), identityKey, arcClient, logger, paymentScripts,
			newKnownTxReader(storageProvider.KnownTxEntity(), storageProvider.TransactionEntity(), storageProvider.OutputsEntity()), defaultOutputs, nodeWallet.pots)
	}
	// The toolbox lazily initializes its storage manager on the first read
	// or write. Do that here before any scanner, worker or HTTP route uses it.
	initCtx, cancel := context.WithTimeout(context.Background(), walletStorageInitializationTimeout)
	_, initErr := storageManager.MakeAvailable(initCtx)
	cancel()
	if initErr != nil {
		logger.Warn("wallet storage initialization failed")
	}
	if err := sweepDepositTemps(nodeWallet.depositPath); err != nil {
		logger.Warn("wallet deposit staging files could not all be removed", "error_class", netguard.ErrorClass(err))
	}
	nodeWallet.abortAbandonedActions() // once, before the first scan (abandoned.go)
	nodeWallet.startWaitingTransactionRetry(walletRetryInterval, walletRetryMinimumAge)
	return nodeWallet, nil
}

// RunAutoScan runs a UTXO scan immediately, then every interval. This ensures
// external payments (from other wallets, exchanges, etc.) are discovered and
// internalized without operator intervention. Without this, nonce minting and
// wallet operations silently fail because go-wallet-toolbox only knows about
// UTXOs it created or internalized via BEEF.
//
// Blocks until ctx is cancelled. Run in a goroutine.
func (nw *NodeWallet) RunAutoScan(ctx context.Context, interval time.Duration) {
	if nw.scanner == nil {
		nw.logger.Warn("auto-scan disabled: no ARC client for merkle proofs")
		return
	}
	// Scan immediately on boot
	nw.runScan()

	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			nw.runScan()
		}
	}
}

// ScannerAvailable reports whether the UTXO scanner is configured.
func (nw *NodeWallet) ScannerAvailable() bool {
	return nw.scanner != nil
}

// SpendableOutputCount returns the number of wallet-tracked outputs.
// Used by status checks to detect empty wallets.
func (nw *NodeWallet) SpendableOutputCount() int {
	result, err := nw.inner.ListOutputs(context.Background(), sdk.ListOutputsArgs{
		Basket: "default",
	}, "anvil")
	if err != nil {
		return 0
	}
	return len(result.Outputs)
}

// Close shuts down the wallet, its storage and the invoice store (wallet_close.go).
func (nw *NodeWallet) Close() { nw.closeOnce.Do(nw.shutdown) }

// saveInvoice persists an invoice to LevelDB.
func (nw *NodeWallet) saveInvoice(inv *Invoice) error {
	data, err := json.Marshal(inv)
	if err != nil {
		return err
	}
	return nw.invoiceDB.Put([]byte(inv.ID), data, invoiceSyncWrite)
}

// loadInvoice loads an invoice from LevelDB by ID.
func (nw *NodeWallet) loadInvoice(id string) (*Invoice, error) {
	data, err := nw.invoiceDB.Get([]byte(id), nil)
	if err != nil {
		return nil, err
	}
	var inv Invoice
	if err := json.Unmarshal(data, &inv); err != nil {
		return nil, err
	}
	return &inv, nil
}

// RegisterRoutes adds wallet REST endpoints to the given mux.
// All wallet endpoints require authentication (caller adds middleware).
func (nw *NodeWallet) RegisterRoutes(mux *http.ServeMux, requireAuth func(http.HandlerFunc) http.HandlerFunc) {
	// App-facing endpoints (per ARCHITECTURE.md)
	mux.HandleFunc("POST /wallet/invoice", requireAuth(nw.handleInvoice))
	mux.HandleFunc("GET /wallet/invoice/{id}", requireAuth(nw.handleGetInvoice))
	mux.HandleFunc("POST /wallet/send", requireAuth(nw.handleSend))
	mux.HandleFunc("POST /wallet/internalize", requireAuth(nw.handleInternalize))
	mux.HandleFunc("GET /wallet/outputs", requireAuth(nw.handleListOutputs))
	mux.HandleFunc("POST /wallet/scan", requireAuth(nw.handleScan))
	mux.HandleFunc("GET /wallet/summary", requireAuth(nw.handleSummary))

	// Low-level toolbox endpoints (for advanced use)
	mux.HandleFunc("POST /wallet/create-action", requireAuth(nw.handleCreateAction))
	mux.HandleFunc("POST /wallet/sign-action", requireAuth(nw.handleSignAction))
}

// --- Handlers ---

// handleListOutputs lists every output of a basket, read in bounded pages.
func (nw *NodeWallet) handleListOutputs(w http.ResponseWriter, r *http.Request) {
	args := sdk.ListOutputsArgs{Basket: r.URL.Query().Get("basket")}
	result, err := ListAllOutputs(r.Context(), nw.inner, args, "anvil") // basket_pages.go
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, result)
}
