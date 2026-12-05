package wallet

import (
	"context"
	"encoding/hex"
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
	bondSats       uint64
}

// NewScanner creates a UTXO scanner for the node's identity address.
func NewScanner(
	inner *wtkwallet.Wallet,
	identityKey *ec.PrivateKey,
	arcClient *txrelay.ARCClient,
	logger *slog.Logger,
	paymentScripts *PaymentScriptStore,
	rawTxs rawTransactionReader,
) *Scanner {
	return &Scanner{
		inner:          inner,
		identityKey:    identityKey,
		arcClient:      arcClient,
		logger:         logger,
		httpClient:     netguard.TrustedClient(netguard.TimeoutOptions(30 * time.Second)),
		paymentScripts: paymentScripts,
		rawTxs:         rawTxs,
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
	s.logger.Info("scanner: starting UTXO scan", "address", address)

	// Query WhatsOnChain for unspent outputs
	utxos, err := s.fetchUTXOs(address)
	if err != nil {
		return nil, fmt.Errorf("fetch UTXOs from WhatsOnChain: %w", err)
	}

	result := &ScanResult{
		Address:    address,
		UTXOsFound: len(utxos),
	}

	if len(utxos) == 0 {
		s.logger.Info("scanner: no UTXOs found", "address", address)
		return result, nil
	}

	// 3. Check which UTXOs the wallet already knows about
	knownSet, err := s.buildKnownSet(ctx)
	if err != nil {
		return nil, fmt.Errorf("read wallet state before inserting: %w", err)
	}

	// 4. For each unknown confirmed UTXO: fetch raw tx + merkle proof → BEEF → internalize
	for _, utxo := range utxos {
		detail := ScanDetail{
			TxID:     utxo.TxHash,
			Vout:     utxo.TxPos,
			Satoshis: utxo.Value,
		}

		key := fmt.Sprintf("%s:%d", utxo.TxHash, utxo.TxPos)
		if knownSet[key] {
			if record, ok := target.paymentRecord(utxo); ok && record.PendingTxID != "" {
				if err := s.paymentScripts.Complete(record, utxo.TxHash, utxo.TxPos); err != nil {
					detail.Status = "error"
					detail.Error = "known payment's pending marker could not be cleared"
					result.Errors++
					result.Details = append(result.Details, detail)
					continue
				}
			}
			detail.Status = "already_known"
			result.AlreadyKnown++
			result.Details = append(result.Details, detail)
			continue
		}

		// Must be confirmed to have a merkle proof
		if utxo.Height <= 0 {
			detail.Status = "skipped"
			detail.Error = "unconfirmed — need merkle proof for BEEF"
			result.Details = append(result.Details, detail)
			continue
		}

		// Fetch raw transaction hex from WhatsOnChain
		rawTxHex, err := s.fetchRawTx(utxo.TxHash)
		if err != nil {
			detail.Status = "error"
			detail.Error = fmt.Sprintf("fetch raw tx: %v", err)
			result.Errors++
			result.Details = append(result.Details, detail)
			continue
		}

		// Decode the raw transaction bytes WhatsOnChain returned.
		txBytesRaw, txParseErr := hex.DecodeString(rawTxHex)
		if txParseErr != nil {
			detail.Status = "error"
			detail.Error = fmt.Sprintf("decode raw tx: %v", txParseErr)
			result.Errors++
			result.Details = append(result.Details, detail)
			continue
		}

		// fetchRawTx trusts WhatsOnChain for the bytes themselves; verify
		// here, before parsing, that the RAW bytes actually fetched hash to
		// utxo.TxHash — the same way content.verifyTxidMatch
		// (internal/content/txid_verify.go) verifies a fetched tx's raw
		// bytes, hashing exactly what was received rather than a parsed
		// transaction's TxID(). go-sdk's decoder accepts non-minimal
		// CompactSize varints but its encoder always re-emits the minimal
		// form (transaction/parse_guard.go's readVarInt, transaction.go's
		// appendVarInt), so a parse-then-reserialize round trip is not
		// guaranteed byte-identical to what was fetched: checking
		// parsedTx.TxID() after parsing would verify a reserialization of
		// the bytes, not the bytes themselves. Everything below — the
		// parse, the merkle proof fetch, the BEEF, the outpoint — is keyed
		// off these same bytes, so this one check protects all of it.
		if !fetchedTxMatches(txBytesRaw, utxo.TxHash) {
			detail.Status = "error"
			detail.Error = fmt.Sprintf("fetched tx bytes do not hash to requested %s", utxo.TxHash)
			result.Errors++
			result.Details = append(result.Details, detail)
			continue
		}

		parsedTx, txParseErr := transaction.NewTransactionFromBytes(txBytesRaw)
		if txParseErr != nil {
			detail.Status = "error"
			detail.Error = fmt.Sprintf("parse tx: %v", txParseErr)
			result.Errors++
			result.Details = append(result.Details, detail)
			continue
		}

		// Fetch merkle proof (tries ARC then WoC TSC fallback)
		if utxo.Height > int64(^uint32(0)) {
			detail.Status = "error"
			detail.Error = "block height exceeds uint32 range"
			result.Errors++
			result.Details = append(result.Details, detail)
			continue
		}
		merkleHex, err := s.fetchMerkleProof(ctx, utxo.TxHash, uint32(utxo.Height))
		if err != nil {
			detail.Status = "error"
			detail.Error = fmt.Sprintf("fetch merkle proof: %v", err)
			result.Errors++
			result.Details = append(result.Details, detail)
			continue
		}

		// Build BEEF from parsed tx + merkle path
		beefBytes, err := buildBEEFFromTx(parsedTx, merkleHex)
		if err != nil {
			detail.Status = "error"
			detail.Error = fmt.Sprintf("build BEEF: %v", err)
			result.Errors++
			result.Details = append(result.Details, detail)
			continue
		}

		record, basket := target.destination(utxo)
		switch basket {
		case EarningsBasket:
			err = InternalizeEarnings(ctx, s.inner, beefBytes, utxo.TxPos, EarningsDerivation{
				Protocol: record.Protocol, KeyID: record.KeyID, Counterparty: record.Counterparty,
			}, "Scanned received payment", nil, "anvil-scanner")
		case BondBasket:
			err = internalizeBasketOutput(ctx, s.inner, beefBytes, utxo.TxPos, BondBasket, "",
				"Scanned bond output", nil, "anvil-scanner")
		default:
			err = s.importDefault(ctx, beefBytes, parsedTx, utxo)
		}
		if err != nil {
			detail.Status = "error"
			detail.Error = fmt.Sprintf("internalize: %v", err)
			result.Errors++
			result.Details = append(result.Details, detail)
			continue
		}
		if basket == BondBasket && target.bondHeld != nil {
			*target.bondHeld += utxo.Value
		}
		if basket == EarningsBasket && record.PendingTxID != "" {
			if err := s.paymentScripts.Complete(record, utxo.TxHash, utxo.TxPos); err != nil {
				detail.Status = "error"
				detail.Error = "payment was inserted but its pending marker could not be cleared"
				result.Errors++
				result.Details = append(result.Details, detail)
				continue
			}
		}

		detail.Status = "internalized"
		result.Internalized++
		result.TotalSatoshis += utxo.Value
		result.Details = append(result.Details, detail)

		s.logger.Info("scanner: internalized UTXO",
			"txid", utxo.TxHash,
			"vout", utxo.TxPos,
			"satoshis", utxo.Value,
		)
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
	_, err = s.inner.SignAction(ctx, sdk.SignActionArgs{
		Reference: st.Reference,
		Spends:    spends,
	}, "anvil-scanner")
	if err != nil {
		return fmt.Errorf("sign action: %w", err)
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
	known := make(map[string]bool)
	for _, basket := range []string{"default", EarningsBasket, BondBasket} {
		err := EachOutput(ctx, s.inner, sdk.ListOutputsArgs{Basket: basket}, "anvil-scanner", func(out sdk.Output) bool {
			known[fmt.Sprintf("%s:%d", out.Outpoint.Txid, out.Outpoint.Index)] = true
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
