package content

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/BSVanon/Anvil/internal/txsource"
)

// This file holds Server's remote-fetch logic — the sources fetchRawTx
// tries, in order, to get a transaction's raw hex: a local tx folder, the
// block cache, a single-tx P2P fetch, an outside provider list (default:
// WhatsOnChain, then BananaBlocks, then Bitails — WhatsOnChain alone when
// SetProviders was never called), and a P2P block fetch. serve.go holds
// HTTP serving and inscription parsing.

// fetchRawTx gets the raw transaction hex.
// Tries: tx folder → block cache → P2P individual tx → provider list (or
// plain WhatsOnChain) → P2P block fetch.
// Every source is checked with verifyTxidMatch before its bytes are
// accepted: a mismatch is treated exactly like that source failing, so
// fetchRawTx moves on to the next one rather than ever returning (and so
// ServeContent ever caching or serving) bytes that are not the requested tx.
func (s *Server) fetchRawTx(ctx context.Context, txid string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	// Local transaction folder — a permanent copy outside any outside
	// provider's control, tried before every other source. See
	// internal/txsource.
	if s.txFolder != nil {
		raw, err := s.txFolder.FetchRawTx(txid)
		if err == nil {
			return hex.EncodeToString(raw), nil
		}
		if errors.Is(err, txsource.ErrMismatch) {
			// Re-wrap as errTxidMismatch (this package's own sentinel, from
			// txid_verify.go) so logTxidMismatch classifies this correctly
			// as a hash mismatch rather than its "failed to decode" branch
			// — txsource.ErrMismatch alone doesn't satisfy errors.Is(_,
			// errTxidMismatch), since it's a different, independent
			// sentinel from a different package.
			s.txidMismatchLimiter.logTxidMismatch("tx_folder", txid, fmt.Errorf("%w: %v", errTxidMismatch, err))
		}
	}

	// Check block cache first (instant if block was previously bootstrapped)
	if s.blockSource != nil {
		if rawHex, ok := s.blockSource.LookupCachedTx(txid); ok {
			verr := verifyTxidMatch(rawHex, txid)
			if verr == nil {
				return rawHex, nil
			}
			s.txidMismatchLimiter.logTxidMismatch("block_cache", txid, verr)
		}
	}

	// Try P2P individual tx
	if s.p2pSource != nil {
		rawHex, err := s.p2pSource.FetchRawTx(txid)
		if err == nil {
			verr := verifyTxidMatch(rawHex, txid)
			if verr == nil {
				return rawHex, nil
			}
			s.txidMismatchLimiter.logTxidMismatch("p2p_tx", txid, verr)
		}
	}

	// Try the outside provider list if one is configured (SetProviders),
	// else fall back to the original WhatsOnChain-only step — both
	// verified internally (see fetchRawTxFromProviders / fetchRawTxFromWoC).
	rawHex, err := s.fetchRawTxFromProviders(ctx, txid)
	if err == nil {
		return rawHex, nil
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}

	// Last resort: fetch from block via P2P
	if s.blockSource != nil {
		blockHash := s.findBlockHash(txid)
		if blockHash != "" {
			rawHex, err := s.blockSource.FetchTxFromBlock(txid, blockHash)
			if err == nil {
				verr := verifyTxidMatch(rawHex, txid)
				if verr == nil {
					return rawHex, nil
				}
				s.txidMismatchLimiter.logTxidMismatch("p2p_block", txid, verr)
			}
		}

		// If we have a cached block that might contain this tx (same-block siblings),
		// the BlockTxFetcher's cache will handle it automatically on retry.
	}

	return "", fmt.Errorf("all sources failed for tx %s", txid)
}

// findBlockHash tries to determine which block contains a transaction.
// Tries multiple WoC endpoints since large txs may not be indexed on all of them.
func (s *Server) findBlockHash(txid string) string {
	// Try 1: WoC tx status (works for normal txs)
	if hash := s.tryWoCStatus(txid); hash != "" {
		return hash
	}

	// Try 2: WoC TSC proof — the "target" field is the block hash
	if hash := s.tryWoCProof(txid); hash != "" {
		return hash
	}

	// Try 3: WoC confirmation endpoint
	if hash := s.tryWoCConfirmation(txid); hash != "" {
		return hash
	}

	return ""
}

func (s *Server) tryWoCStatus(txid string) string {
	url := fmt.Sprintf("%s/tx/%s/status", s.wocURL, txid)
	resp, err := s.client.Get(url)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return ""
	}

	var status struct {
		BlockHeight int    `json:"block_height"`
		BlockHash   string `json:"block_hash"`
	}
	if err := decodeWoCMetadata(resp.Body, &status); err != nil {
		return ""
	}
	if status.BlockHash != "" {
		return status.BlockHash
	}
	if status.BlockHeight > 0 && s.headerLookup != nil {
		return s.headerLookup(status.BlockHeight)
	}
	return ""
}

func (s *Server) tryWoCProof(txid string) string {
	url := fmt.Sprintf("%s/tx/%s/proof/tsc", s.wocURL, txid)
	resp, err := s.client.Get(url)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return ""
	}

	// TSC proof can be an array or single object
	var proofs []struct {
		Target string `json:"target"`
	}
	if err := decodeWoCMetadata(resp.Body, &proofs); err != nil {
		return ""
	}
	if len(proofs) > 0 && proofs[0].Target != "" {
		return proofs[0].Target
	}
	return ""
}

func (s *Server) tryWoCConfirmation(txid string) string {
	// Try the basic tx endpoint which sometimes includes blockheight
	url := fmt.Sprintf("%s/tx/%s", s.wocURL, txid)
	resp, err := s.client.Get(url)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return ""
	}

	var tx struct {
		BlockHeight int    `json:"blockheight"`
		BlockHash   string `json:"blockhash"`
	}
	if err := decodeWoCMetadata(resp.Body, &tx); err != nil {
		return ""
	}
	if tx.BlockHash != "" {
		return tx.BlockHash
	}
	if tx.BlockHeight > 0 && s.headerLookup != nil {
		return s.headerLookup(tx.BlockHeight)
	}
	return ""
}

// fetchRawTxFromProviders tries s.providers (internal/txsource) — by
// default WhatsOnChain, then BananaBlocks, then Bitails, or whatever
// [providers].order configured — and converts the first verified hit to
// hex. s.providers.FetchRawTx already verifies the bytes hash to txid
// before returning them, so no further check is needed here. When no
// provider list was wired (SetProviders never called — true for every
// test and deployment that predates this field), it falls back to the
// original WhatsOnChain-only path, unchanged.
func (s *Server) fetchRawTxFromProviders(ctx context.Context, txid string) (string, error) {
	if s.providers == nil {
		return s.fetchRawTxFromWoC(ctx, txid)
	}
	raw, _, err := s.providers.FetchRawTx(ctx, txid)
	if err != nil {
		return "", err
	}
	return hex.EncodeToString(raw), nil
}

// fetchRawTxFromWoC gets the raw transaction hex from WhatsOnChain API,
// verified against txid. The dedicated hex endpoint is tried first; a
// non-200 status, or a 200 reply whose bytes don't hash to txid, falls
// through to the JSON endpoint's embedded hex field, which is verified the
// same way before being returned. This is the original, pre-[providers]
// single-source path — kept exactly as it was, reachable whenever no
// provider list has been wired via SetProviders.
func (s *Server) fetchRawTxFromWoC(ctx context.Context, txid string) (string, error) {
	url := fmt.Sprintf("%s/tx/%s/hex", s.wocURL, txid)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", err
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusOK {
		body, err := readWoCBody(resp.Body)
		if err != nil {
			return "", err
		}
		rawHex := strings.TrimSpace(string(body))
		verr := verifyTxidMatch(rawHex, txid)
		if verr == nil {
			return rawHex, nil
		}
		s.txidMismatchLimiter.logTxidMismatch("whatsonchain_hex", txid, verr)
		// Bytes didn't hash to txid — fall through to the JSON endpoint
		// below, same as a non-200 status would.
	}

	// Try JSON endpoint as fallback
	url2 := fmt.Sprintf("%s/tx/%s", s.wocURL, txid)
	req2, err := http.NewRequestWithContext(ctx, http.MethodGet, url2, nil)
	if err != nil {
		return "", err
	}
	resp2, err := s.client.Do(req2)
	if err != nil {
		return "", fmt.Errorf("WoC returned %d", resp.StatusCode)
	}
	defer resp2.Body.Close()
	var txData struct {
		Hex string `json:"hex"`
	}
	if err := decodeWoCJSON(resp2.Body, &txData); err != nil {
		return "", fmt.Errorf("decode tx: %w", err)
	}
	rawHex := strings.TrimSpace(txData.Hex)
	if verr := verifyTxidMatch(rawHex, txid); verr != nil {
		s.txidMismatchLimiter.logTxidMismatch("whatsonchain_json", txid, verr)
		return "", verr
	}
	return rawHex, nil
}
