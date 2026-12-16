package wallet

import (
	"context"
	"encoding/hex"
	"fmt"

	"github.com/bsv-blockchain/go-sdk/transaction"
)

// preparedCoin is a listed coin with everything an insertion needs already
// fetched, so the insertion itself makes no network call.
type preparedCoin struct {
	utxo wocUTXO
	tx   *transaction.Transaction
	beef []byte
}

func outpointKey(txid string, vout uint32) string { return fmt.Sprintf("%s:%d", txid, vout) }

func failedScan(detail ScanDetail, status, reason string) (preparedCoin, ScanDetail, bool) {
	detail.Status, detail.Error = status, reason
	return preparedCoin{}, detail, false
}

// prepare fetches the raw transaction and merkle proof of a listed coin and
// builds its BEEF. On failure the returned detail carries the outcome:
// "skipped" for an unconfirmed coin, "error" for everything else.
func (s *Scanner) prepare(ctx context.Context, utxo wocUTXO) (preparedCoin, ScanDetail, bool) {
	detail := ScanDetail{TxID: utxo.TxHash, Vout: utxo.TxPos, Satoshis: utxo.Value}

	// Must be confirmed to have a merkle proof
	if utxo.Height <= 0 {
		return failedScan(detail, "skipped", "unconfirmed — need merkle proof for BEEF")
	}

	// Fetch raw transaction hex from WhatsOnChain
	rawTxHex, err := s.fetchRawTx(utxo.TxHash)
	if err != nil {
		return failedScan(detail, "error", fmt.Sprintf("fetch raw tx: %v", err))
	}

	// Decode the raw transaction bytes WhatsOnChain returned.
	txBytesRaw, txParseErr := hex.DecodeString(rawTxHex)
	if txParseErr != nil {
		return failedScan(detail, "error", fmt.Sprintf("decode raw tx: %v", txParseErr))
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
		return failedScan(detail, "error", fmt.Sprintf("fetched tx bytes do not hash to requested %s", utxo.TxHash))
	}

	parsedTx, txParseErr := transaction.NewTransactionFromBytes(txBytesRaw)
	if txParseErr != nil {
		return failedScan(detail, "error", fmt.Sprintf("parse tx: %v", txParseErr))
	}

	// Fetch merkle proof (tries ARC then WoC TSC fallback)
	if utxo.Height > int64(^uint32(0)) {
		return failedScan(detail, "error", "block height exceeds uint32 range")
	}
	merkleHex, err := s.fetchMerkleProof(ctx, utxo.TxHash, uint32(utxo.Height))
	if err != nil {
		return failedScan(detail, "error", fmt.Sprintf("fetch merkle proof: %v", err))
	}

	// Build BEEF from parsed tx + merkle path
	beefBytes, err := buildBEEFFromTx(parsedTx, merkleHex)
	if err != nil {
		return failedScan(detail, "error", fmt.Sprintf("build BEEF: %v", err))
	}
	return preparedCoin{utxo: utxo, tx: parsedTx, beef: beefBytes}, detail, true
}

// insert puts a prepared coin where the target's pot policy says, under the
// pots lock the caller holds, and records the outcome in detail and result.
func (s *Scanner) insert(ctx context.Context, target scanTarget, coin preparedCoin, detail *ScanDetail, result *ScanResult) {
	utxo := coin.utxo
	record, basket := target.destination(utxo)
	var err error
	switch basket {
	case EarningsBasket:
		if record.Protocol == invoiceProtocol &&
			(uint64(utxo.TxPos) >= uint64(len(coin.tx.Outputs)) ||
				coin.tx.Outputs[utxo.TxPos].LockingScript == nil ||
				hex.EncodeToString(*coin.tx.Outputs[utxo.TxPos].LockingScript) != record.ScriptHex) {
			detail.Status, detail.Error = "error", "output does not pay the invoice address"
			result.Errors++
			return
		}
		err = InternalizeEarnings(ctx, s.internalizer(), coin.beef, utxo.TxPos, EarningsDerivation{
			Protocol: record.Protocol, KeyID: record.KeyID, Counterparty: record.Counterparty,
		}, "Scanned received payment", nil, "anvil-scanner")
	case BondBasket:
		err = internalizeBasketOutput(ctx, s.internalizer(), coin.beef, utxo.TxPos, BondBasket, "",
			"Scanned bond output", nil, "anvil-scanner")
	default:
		err = s.importDefault(ctx, coin.beef, coin.tx, utxo)
	}
	if err != nil {
		detail.Status = "error"
		detail.Error = fmt.Sprintf("internalize: %v", err)
		result.Errors++
		return
	}
	if basket == BondBasket && target.bondHeld != nil {
		*target.bondHeld += utxo.Value
	}
	if basket == EarningsBasket && record.PendingTxID != "" {
		if err := s.paymentScripts.Complete(record, utxo.TxHash, utxo.TxPos); err != nil {
			detail.Status = "error"
			detail.Error = "payment was inserted but its pending marker could not be cleared"
			result.Errors++
			return
		}
	}

	detail.Status = "internalized"
	result.Internalized++
	result.TotalSatoshis += utxo.Value

	s.logger.Info("scanner: internalized UTXO",
		"txid", utxo.TxHash,
		"vout", utxo.TxPos,
		"satoshis", utxo.Value,
	)
}

// internalizer is the wallet the scanner inserts through: the bare toolbox
// wallet (the scanner holds the pots lock itself), or a test's stand-in.
func (s *Scanner) internalizer() earningsInternalizer {
	if s.insertInto != nil {
		return s.insertInto
	}
	return s.inner
}
