package spv

import (
	"context"
	"encoding/hex"
	"fmt"

	"github.com/bsv-blockchain/go-sdk/transaction"
)

// FetchBEEFQuiet is FetchBEEF without its per-fetch Info log line, which
// names the txid. It is for a caller that keeps its own logs to counts, such
// as the node wallet's status checks; the sources, checks and errors are
// FetchBEEF's own. Its upstream requests are bound to ctx as well as to
// FetchBEEF's own timeouts.
func (f *ProofFetcher) FetchBEEFQuiet(ctx context.Context, txid string) ([]byte, string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	beefBytes, source, _, err := f.fetchBEEF(ctx, txid)
	if err != nil {
		return nil, "", err
	}
	return beefBytes, source, nil
}

// fetchBEEF is FetchBEEF's body: the Atomic BEEF, the source that supplied
// the merkle proof, and the block height it names.
func (f *ProofFetcher) fetchBEEF(ctx context.Context, txid string) ([]byte, string, uint32, error) {
	if err := ctx.Err(); err != nil {
		return nil, "", 0, err
	}
	if f.configuredSourcesMissing() {
		return nil, "", 0, ErrNoStatusSource
	}
	// 1. Fetch raw transaction hex: local folder → provider list (or, with
	// neither configured, the original WhatsOnChain-only path).
	rawHex, err := f.fetchRawTx(ctx, txid)
	if err != nil {
		return nil, "", 0, fmt.Errorf("fetch raw tx: %w", err)
	}

	// 2. Parse to get the Transaction object
	rawBytes, err := hex.DecodeString(rawHex)
	if err != nil {
		return nil, "", 0, fmt.Errorf("decode raw tx hex: %w", err)
	}
	tx, err := transaction.NewTransactionFromBytes(rawBytes)
	if err != nil {
		return nil, "", 0, fmt.Errorf("parse raw tx: %w", err)
	}

	// 3+4. Resolve block height and merkle proof together — see
	// fetcher_providers.go's fetchHeightAndProof for the fallback chain
	// (ARC, then WhatsOnChain, then, once configured, the provider list
	// and this node's own header store).
	blockHeight, merkleHex, source, err := f.fetchHeightAndProof(ctx, txid)
	if err != nil {
		return nil, "", 0, err
	}

	// 5. Build Atomic BEEF
	beefBytes, err := buildBEEF(tx, merkleHex)
	if err != nil {
		return nil, "", 0, fmt.Errorf("build BEEF: %w", err)
	}
	return beefBytes, source, blockHeight, nil
}
