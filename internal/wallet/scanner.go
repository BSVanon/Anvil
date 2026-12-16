package wallet

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/BSVanon/Anvil/internal/netguard"
	"github.com/BSVanon/Anvil/internal/txrelay"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/transaction/template/p2pkh"
	sdk "github.com/bsv-blockchain/go-sdk/wallet"
	wtkwallet "github.com/bsv-blockchain/go-wallet-toolbox/pkg/wallet"
)

// wocUTXO is an unspent output from the WhatsOnChain API.
type wocUTXO struct {
	TxHash string `json:"tx_hash"`
	TxPos  uint32 `json:"tx_pos"`
	Value  uint64 `json:"value"`
	Height int64  `json:"height"`
}

// wocUnspentResponse is the wrapper returned by WoC's /unspent/all endpoint.
type wocUnspentResponse struct {
	Result []wocUTXO `json:"result"`
	Error  string    `json:"error"`
}

// ScanResult summarizes a UTXO scan operation.
type ScanResult struct {
	Address       string       `json:"address"`
	UTXOsFound    int          `json:"utxos_found"`
	Internalized  int          `json:"internalized"`
	AlreadyKnown  int          `json:"already_known"`
	Errors        int          `json:"errors"`
	TotalSatoshis uint64       `json:"total_satoshis"`
	Details       []ScanDetail `json:"details,omitempty"`
}

// ScanDetail is the per-UTXO outcome of a scan.
type ScanDetail struct {
	TxID     string `json:"txid"`
	Vout     uint32 `json:"vout"`
	Satoshis uint64 `json:"satoshis"`
	Status   string `json:"status"` // "internalized", "already_known", "skipped", "error"
	Error    string `json:"error,omitempty"`
}

// Scanner discovers UTXOs at the node's identity address and internalizes
// them into the wallet as BEEF. This bridges the gap where external payments
// (from other wallets, exchanges, etc.) land on-chain but are invisible to
// go-wallet-toolbox because they weren't received as BEEF.
type Scanner struct {
	inner          *wtkwallet.Wallet
	identityKey    *ec.PrivateKey
	arcClient      *txrelay.ARCClient
	logger         *slog.Logger
	httpClient     *http.Client
	paymentScripts *PaymentScriptStore
	rawTxs         rawTransactionReader // the wallet's own transactions, for the outpoints they spent
	defaultOutputs defaultOutputStore   // storage outputs compared with the funder's index
	pots           *potsLock            // held from the known set to the last insertion (pots_lock.go)
	bondSats       uint64
	legacySpends   SpendChecker
	legacyProofs   minedSpendProofs

	afterKnownSet     func()                                                                               // test hook: runs under the pots lock, between known set and insertion
	insertInto        earningsInternalizer                                                                 // test hook: stands in for the toolbox wallet on insertion
	createAction      func(context.Context, sdk.CreateActionArgs, string) (*sdk.CreateActionResult, error) // test hook
	abortAction       func(context.Context, sdk.AbortActionArgs, string) (*sdk.AbortActionResult, error)   // test hook
	failedSweepAborts map[string][]byte                                                                    // guarded by pots: unsigned sweeps whose first abort did not complete
}

// NewScanner creates a UTXO scanner for the node's identity address.
func NewScanner(
	inner *wtkwallet.Wallet,
	identityKey *ec.PrivateKey,
	arcClient *txrelay.ARCClient,
	logger *slog.Logger,
	paymentScripts *PaymentScriptStore,
	rawTxs rawTransactionReader,
	defaultOutputs defaultOutputStore,
	pots *potsLock,
) *Scanner {
	paymentScripts.SetLogger(logger)
	return &Scanner{
		inner:          inner,
		identityKey:    identityKey,
		arcClient:      arcClient,
		logger:         logger,
		httpClient:     netguard.TrustedClient(netguard.TimeoutOptions(30 * time.Second)),
		paymentScripts: paymentScripts,
		rawTxs:         rawTxs,
		defaultOutputs: defaultOutputs,
		pots:           pots,
	}
}

// Scan queries WhatsOnChain for UTXOs at the identity address, fetches
// merkle proofs from ARC, builds BEEF, and internalizes each into the wallet.
func (s *Scanner) Scan(ctx context.Context) (*ScanResult, error) {
	return s.scanAll(ctx)
}

// ScanAddress queries WhatsOnChain for UTXOs at the given address, fetches
// merkle proofs from ARC, builds BEEF, and internalizes each into the wallet.
// Use this for invoice-derived addresses or any address the node's WIF controls.
func (s *Scanner) scanAddress(ctx context.Context, address string, target scanTarget) (*ScanResult, error) {
	s.logger.Info("scanner: starting UTXO scan", "identity", target.identity)

	// Query WhatsOnChain for unspent outputs
	utxos, err := s.fetchUTXOs(address)
	if err != nil {
		return nil, fmt.Errorf("fetch UTXOs from WhatsOnChain: %w", err)
	}

	result := &ScanResult{
		Address:    address,
		UTXOsFound: len(utxos),
	}
	if target.checkLegacy {
		if err := s.reconcileLegacyScans(ctx, address, utxos, target.identity); err != nil {
			return nil, fmt.Errorf("check legacy scanned records: %w", err)
		}
	}

	if len(utxos) == 0 {
		s.logger.Info("scanner: no UTXOs found", "identity", target.identity)
		return result, nil
	}
	// A prior scan can have saved an unsigned sweep and then failed to abort
	// it. Release those reservations before the spent check can classify their
	// coins as already known. Startup provides the same recovery after a crash.
	s.pots.Lock()
	err = s.recoverFailedSweepAborts(ctx)
	s.pots.Unlock()
	if err != nil {
		return nil, err
	}

	// Phase 1, outside the pots lock: a first look at the wallet decides which
	// coins need network work, then their transactions and proofs are fetched.
	knownForTarget := s.buildKnownSet
	if !target.identity {
		// Only the identity scan can replace a legacy basket insertion
		// with a sweep. Other addresses keep their existing records.
		knownForTarget = func(ctx context.Context) (map[string]bool, error) {
			return s.readKnownSet(ctx, nil)
		}
	}
	preliminary, err := knownForTarget(ctx)
	if err != nil {
		return nil, fmt.Errorf("read wallet state before fetching: %w", err)
	}
	prepared := make(map[string]preparedCoin)
	failed := make(map[string]ScanDetail)
	spent := make(map[string]bool) // coins the wallet's own storage accounts for (scanner_spent_check.go)
	for _, utxo := range utxos {
		key := outpointKey(utxo.TxHash, utxo.TxPos)
		if preliminary[key] {
			continue
		}
		if known, err := s.walletSpent(ctx, utxo); err != nil || known {
			if err != nil {
				failed[key] = spentCheckFailed(ScanDetail{TxID: utxo.TxHash, Vout: utxo.TxPos, Satoshis: utxo.Value}, err)
			}
			spent[key] = known
			continue
		}
		coin, detail, ok := s.prepare(ctx, utxo)
		if !ok {
			failed[key] = detail
			continue
		}
		prepared[key] = coin
	}

	// Phase 2, under the pots lock: the known set read here is the one the
	// insertions depend on, and no gate insertion or withdrawal runs between
	// its pages and the insertions (pots_lock.go).
	s.pots.Lock()
	defer s.pots.Unlock()
	knownSet, err := knownForTarget(ctx)
	if err != nil {
		return nil, fmt.Errorf("read wallet state before inserting: %w", err)
	}
	if s.afterKnownSet != nil {
		s.afterKnownSet()
	}
	for _, utxo := range utxos {
		detail := ScanDetail{TxID: utxo.TxHash, Vout: utxo.TxPos, Satoshis: utxo.Value}
		key := outpointKey(utxo.TxHash, utxo.TxPos)
		known := knownSet[key] || spent[key]
		if !known && prepared[key].beef != nil {
			// Checked again under the lock: the wallet may have taken the coin
			// since the first look.
			var err error
			if known, err = s.walletSpent(ctx, utxo); err != nil {
				failed[key] = spentCheckFailed(detail, err)
			}
		}
		switch {
		case known:
			detail.Status = "already_known"
			if record, ok := target.paymentRecord(utxo); ok && record.PendingTxID != "" {
				if err := s.paymentScripts.Complete(record, utxo.TxHash, utxo.TxPos); err != nil {
					detail.Status = "error"
					detail.Error = "known payment's pending marker could not be cleared"
					result.Errors++
					break
				}
			}
			result.AlreadyKnown++
		case failed[key].Status != "":
			detail = failed[key]
			if detail.Status == "error" {
				result.Errors++
			}
		case prepared[key].beef != nil:
			s.insert(ctx, target, prepared[key], &detail, result)
		default:
			// Known before the fetch, unknown now: the wallet let go of it while
			// the scan ran (its pending spender failed). It is a candidate next
			// scan, where the spent check runs on it first.
			detail.Status = "skipped"
			detail.Error = "left the wallet during the scan"
		}
		result.Details = append(result.Details, detail)
	}

	s.logger.Info("scanner: scan complete",
		"found", result.UTXOsFound,
		"internalized", result.Internalized,
		"already_known", result.AlreadyKnown,
		"errors", result.Errors,
		"total_sats", result.TotalSatoshis,
	)

	return result, nil
}

// signAndComplete signs the P2PKH input in a signable transaction and completes
// the action via SignAction. This handles the case where createAction returns
// a signable transaction instead of auto-signing.
func (s *Scanner) signAndComplete(ctx context.Context, car *sdk.CreateActionResult, parsedTx *transaction.Transaction, utxo wocUTXO) error {
	st := car.SignableTransaction

	// Find our input in the signable transaction
	// SignableTransaction.Tx is BEEF format, not raw tx bytes
	stTx := &transaction.Transaction{}
	if err := stTx.FromBEEF(st.Tx); err != nil {
		return fmt.Errorf("parse signable tx from BEEF: %w", err)
	}

	inputIndex := -1
	for i, inp := range stTx.Inputs {
		if inp.SourceTXID != nil && inp.SourceTXID.Equal(*parsedTx.TxID()) && inp.SourceTxOutIndex == utxo.TxPos {
			inputIndex = i
			break
		}
	}
	if inputIndex < 0 {
		return fmt.Errorf("could not find outpoint in signable transaction inputs")
	}

	// Sign the P2PKH input
	satoshis := parsedTx.Outputs[utxo.TxPos].Satoshis
	unlock, err := p2pkh.Unlock(s.identityKey, nil)
	if err != nil {
		return fmt.Errorf("create unlock template: %w", err)
	}
	stTx.Inputs[inputIndex].UnlockingScriptTemplate = unlock
	stTx.Inputs[inputIndex].SourceTransaction = parsedTx
	if err := stTx.Sign(); err != nil {
		return fmt.Errorf("sign: %w", err)
	}
	_ = satoshis // used implicitly by the unlock template via SourceTransaction

	unlockScript := stTx.Inputs[inputIndex].UnlockingScript.Bytes()

	// Complete via SignAction
	spends := make(map[uint32]sdk.SignActionSpend)
	spends[uint32(inputIndex)] = sdk.SignActionSpend{
		UnlockingScript: unlockScript,
	}
	result, err := s.inner.SignAction(ctx, sdk.SignActionArgs{
		Reference: st.Reference,
		Spends:    spends,
	}, "anvil-scanner")
	if err != nil {
		return fmt.Errorf("sign action: %w", err)
	}
	for _, sent := range result.SendWithResults {
		if sent.Status == sdk.ActionResultStatusFailed {
			return fmt.Errorf("sign action: broadcast failed")
		}
	}

	return nil
}

// sweepLabel marks the actions that spend an identity coin into default.
const sweepLabel = "p2pkh-funding"

// spendingActionLabels are the labels of the only wallet actions that spend
// a coin the address listing can still show: sweeps of identity coins and
// withdrawals of earnings outputs. Node actions (adverts, sends) spend only
// default change, which the listing never shows.
var spendingActionLabels = []string{sweepLabel, withdrawOriginator}

// buildKnownSet returns a set of "txid:vout" strings for outputs the wallet
// already tracks, so we can skip them during scanning: the unspent outputs of
// each pot, and every outpoint the wallet itself spent as an input of a sweep
// or a withdrawal (the address listing can still show such a coin until the
// spending transaction propagates). Each read is bounded (basket_pages.go).
// A read that fails leaves the set incomplete, so the scan stops: inserting a
// coin the wallet may already hold or have spent is the error this set prevents.
func (s *Scanner) buildKnownSet(ctx context.Context) (map[string]bool, error) {
	legacy, err := legacyScannedOutpoints(ctx, s.defaultOutputs)
	if err != nil {
		return nil, fmt.Errorf("classify default basket funding: %w", err)
	}
	return s.readKnownSet(ctx, legacy)
}

func (s *Scanner) readKnownSet(ctx context.Context, sweepableLegacy map[string]bool) (map[string]bool, error) {
	known := make(map[string]bool)
	for _, basket := range []string{"default", EarningsBasket, BondBasket} {
		err := EachOutput(ctx, s.inner, sdk.ListOutputsArgs{Basket: basket}, "anvil-scanner", func(out sdk.Output) bool {
			key := fmt.Sprintf("%s:%d", out.Outpoint.Txid, out.Outpoint.Index)
			if basket != "default" || !sweepableLegacy[key] {
				known[key] = true
			}
			return true
		})
		if err != nil {
			return nil, fmt.Errorf("list %s basket: %w", basket, err)
		}
	}
	err := EachSpentOutpoint(ctx, s.inner, s.rawTxs, spendingActionLabels, "anvil-scanner", func(outpoint transaction.Outpoint) bool {
		known[fmt.Sprintf("%s:%d", outpoint.Txid, outpoint.Index)] = true
		return true
	})
	if err != nil {
		return nil, fmt.Errorf("list spent outpoints: %w", err)
	}
	return known, nil
}
