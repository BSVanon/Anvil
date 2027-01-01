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
	return s.fetchRawTxLimited(ctx, txid, -1)
}

func (s *Server) fetchRawTxLimited(ctx context.Context, txid string, maxTxBytes int64) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	bounded := maxTxBytes >= 0
	var oversized bool
	verified := func(source, rawHex string) bool {
		if err := verifyTxidMatch(rawHex, txid); err != nil {
			s.txidMismatchLimiter.logTxidMismatch(source, txid, err)
			return false
		}
		return true
	}
	// Local transaction folder — a permanent copy outside any outside
	// provider's control, tried before every other source. See
	// internal/txsource.
	if s.txFolder != nil {
		var raw []byte
		var err error
		if bounded {
			raw, err = s.txFolder.FetchRawTxBounded(ctx, txid, maxTxBytes)
		} else {
			raw, err = s.txFolder.FetchRawTx(txid)
		}
		if err == nil {
			return hex.EncodeToString(raw), nil
		}
		if !bounded && errors.Is(err, txsource.ErrMismatch) {
			// Re-wrap as errTxidMismatch (this package's own sentinel, from
			// txid_verify.go) so logTxidMismatch classifies this correctly
			// as a hash mismatch rather than its "failed to decode" branch
			// — txsource.ErrMismatch alone doesn't satisfy errors.Is(_,
			// errTxidMismatch), since it's a different, independent
			// sentinel from a different package.
			s.txidMismatchLimiter.logTxidMismatch("tx_folder", txid, fmt.Errorf("%w: %v", errTxidMismatch, err))
		}
		oversized = errors.Is(err, txsource.ErrResponseTooLarge)
	}

	// The watcher reads the folder and HTTP providers only. The P2P
	// fetchers and their block cache are shared by the serving path.
	// Check block cache first (instant if block was previously bootstrapped)
	if !bounded && s.blockSource != nil {
		if rawHex, ok := s.blockSource.LookupCachedTx(txid); ok && verified("block_cache", rawHex) {
			return rawHex, nil
		}
	}

	// Try P2P individual tx
	if !bounded && s.p2pSource != nil {
		if rawHex, err := s.p2pSource.FetchRawTx(txid); err == nil && verified("p2p_tx", rawHex) {
			return rawHex, nil
		}
	}

	// Try the outside provider list if one is configured (SetProviders),
	// else fall back to the original WhatsOnChain-only step — both
	// verified internally (see fetchRawTxFromProviders / fetchRawTxFromWoC).
	rawHex, err := s.fetchRawTxFromProviders(ctx, txid, maxTxBytes)
	if err == nil {
		return rawHex, nil
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if oversized || errors.Is(err, ErrInscriptionTooLarge) {
		return "", ErrInscriptionTooLarge
	}

	// Last resort: fetch from block via P2P
	if !bounded && s.blockSource != nil {
		blockHash := s.findBlockHash(txid)
		if blockHash != "" {
			if rawHex, err := s.blockSource.FetchTxFromBlock(txid, blockHash); err == nil && verified("p2p_block", rawHex) {
				return rawHex, nil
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
func (s *Server) fetchRawTxFromProviders(ctx context.Context, txid string, maxTxBytes int64) (string, error) {
	if s.providers == nil {
		if maxTxBytes < 0 {
			return s.fetchRawTxFromWoC(ctx, txid)
		}
		return s.fetchRawTxFromWoCLimited(ctx, txid, maxTxBytes)
	}
	if maxTxBytes >= 0 {
		raw, _, err := s.providers.FetchRawTxBounded(ctx, txid, maxTxBytes)
		if errors.Is(err, txsource.ErrResponseTooLarge) {
			return "", ErrInscriptionTooLarge
		}
		return hex.EncodeToString(raw), err
	}
	raw, _, err := s.providers.FetchRawTx(ctx, txid)
	if err != nil {
		return "", err
	}
	return hex.EncodeToString(raw), nil
}

// fetchRawTxFromWoC gets raw transaction hex from WhatsOnChain's dedicated
// hex endpoint and verifies it against txid. This is the original,
// pre-[providers] single-source path, reachable whenever no provider list
// has been wired via SetProviders.
func (s *Server) fetchRawTxFromWoC(ctx context.Context, txid string) (string, error) {
	return s.fetchRawTxFromWoCLimited(ctx, txid, -1)
}

func (s *Server) fetchRawTxFromWoCLimited(ctx context.Context, txid string, maxTxBytes int64) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	url := fmt.Sprintf("%s/tx/%s/hex", s.wocURL, txid)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", err
	}
	resp, err := s.client.Do(req)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return "", ctxErr
		}
		return "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("WoC /tx/%s/hex returned %s", txid, resp.Status)
	}
	bodyLimit := int64(maxWoCTxHexBytes)
	if maxTxBytes >= 0 {
		bodyLimit = maxTxBytes*2 + 2 // hex plus an optional line ending
	}
	body, err := readWoCBodyLimited(resp.Body, bodyLimit)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return "", ctxErr
		}
		if maxTxBytes >= 0 && errors.Is(err, errWoCResponseTooLarge) {
			return "", ErrInscriptionTooLarge
		}
		return "", err
	}
	rawHex := strings.TrimSpace(string(body))
	if maxTxBytes >= 0 && int64(len(rawHex)) > maxTxBytes*2 {
		return "", ErrInscriptionTooLarge
	}
	if verr := verifyTxidMatch(rawHex, txid); verr != nil {
		if maxTxBytes < 0 {
			s.txidMismatchLimiter.logTxidMismatch("whatsonchain_hex", txid, verr)
		}
		return "", verr
	}
	return rawHex, nil
}
