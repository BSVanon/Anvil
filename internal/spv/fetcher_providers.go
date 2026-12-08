package spv

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/BSVanon/Anvil/internal/logquiet"
	"github.com/BSVanon/Anvil/internal/txsource"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

// This file holds every raw-transaction and merkle-proof fetch/convert
// function for ProofFetcher: the original ARC+WhatsOnChain-only functions
// (fetchRawTxFromWoCOnly, fetchMerkleProof, fetchMerkleProofFromWoC), the
// TSC-to-BRC74 conversion they share with the provider list (which now
// refuses a malformed node instead of building a path with a nil hash), and
// the local-folder/provider-list dispatch that runs ahead of them once
// SetTxFolder/SetProviders have been wired. A provider-list proof is used
// only once it checks out against this node's own headers (SetHeaderLookup);
// see fetcher_proofcheck.go. fetcher.go holds ProofFetcher's identity,
// construction, and its two top-level public operations (FetchBEEF,
// TxStatus).

// fetchHeightAndProof resolves a confirmed tx's block height and merkle
// path together. Height always starts from fetchBlockHeight (ARC, then
// WhatsOnChain). With no provider list configured, this is exactly
// FetchBEEF's original steps 3 and 4: a height-lookup failure or a
// definitive "unconfirmed" both stop here, and the proof comes from
// fetchMerkleProof (ARC, then WhatsOnChain's TSC endpoint). With a provider
// list configured, a height-lookup failure (as opposed to a definitive
// "unconfirmed", which fetchBlockHeight now reports only from WhatsOnChain's
// own record of this txid) no longer stops things: see
// fetchHeightAndProofWithProviders.
func (f *ProofFetcher) fetchHeightAndProof(ctx context.Context, txid string) (uint32, string, string, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	blockHeight, heightErr := f.fetchBlockHeight(ctx, txid)

	if f.providers == nil {
		if heightErr != nil {
			return 0, "", "", fmt.Errorf("tx not confirmed or height unknown: %w", heightErr)
		}
		if blockHeight == 0 {
			return 0, "", "", fmt.Errorf("tx %s is unconfirmed — no merkle proof available", txid)
		}
		merkleHex, source, err := f.fetchMerkleProof(ctx, txid, blockHeight)
		if err != nil {
			return 0, "", "", fmt.Errorf("fetch merkle proof: %w", err)
		}
		return blockHeight, merkleHex, source, nil
	}

	// A definitive "unconfirmed" (fetchBlockHeight succeeded and said 0,
	// rather than erroring) is a real answer, not a failure to work
	// around: asking three more providers for a mempool tx's (nonexistent)
	// proof would spend their tight rate budgets (Bitails: 1,000/day) for
	// no possible gain, so this still stops here exactly like the
	// no-providers path above.
	if heightErr == nil && blockHeight == 0 {
		return 0, "", "", fmt.Errorf("tx %s is unconfirmed — no merkle proof available", txid)
	}

	return f.fetchHeightAndProofWithProviders(ctx, txid, blockHeight)
}

// fetchHeightAndProofWithProviders is fetchHeightAndProof's path once
// SetProviders has been wired. blockHeight is whatever fetchBlockHeight
// already resolved: possibly 0, when ARC and WhatsOnChain's tx-info endpoint
// both failed or were unreachable. ARC's own merkle path is still tried
// first, exactly as fetchMerkleProof already does. Only then does the
// provider list get a turn, one provider at a time and in its configured
// order: a provider's proof is used only once checkProviderProof finds that
// it converts cleanly, that its height is resolved (from its block-hash
// target through this node's own headers, or from the height ARC or
// WhatsOnChain gave) and that the merkle root it computes is this node's own
// header root at that height. Any other proof is passed over and the next
// provider is asked. That check is in addition to, never instead of, the
// SPV verification every consumer still runs on the BEEF built from the
// returned path before caching or serving it (internal/api's
// fetchedBEEFVerified / fetchedBEEFSPVVerified).
func (f *ProofFetcher) fetchHeightAndProofWithProviders(ctx context.Context, txid string, blockHeight uint32) (uint32, string, string, error) {
	if f.arcClient != nil {
		arcResp, err := f.arcClient.QueryStatusContext(ctx, txid)
		if err == nil && arcResp.MerklePath != "" {
			return blockHeight, arcResp.MerklePath, BEEFSourceARC, nil
		}
	}

	var height uint32
	var merkleHex, source string
	err := f.providers.FetchProofEach(ctx, txid, func(p txsource.Proof) error {
		h, mh, err := f.checkProviderProof(txid, p, blockHeight)
		if err != nil {
			return err
		}
		height, merkleHex, source = h, mh, p.Source
		return nil
	})
	if err != nil {
		return 0, "", "", fmt.Errorf("no provider proof checked out for tx %s: %w", txid, err)
	}
	return height, merkleHex, source, nil
}

// fetchRawTx gets the raw transaction hex. Tries, in order: the local tx
// folder (if SetTxFolder was called), then the configured provider list
// (if SetProviders was called), falling back to the original
// WhatsOnChain-only path (fetchRawTxFromWoCOnly) when neither is wired —
// so every existing caller of NewProofFetcher that never calls either
// setter keeps behaving exactly as before this field existed.
func (f *ProofFetcher) fetchRawTx(ctx context.Context, txid string) (string, error) {
	if f.folder != nil {
		raw, err := f.folder.FetchRawTx(txid)
		if err == nil {
			return hex.EncodeToString(raw), nil
		}
		if errors.Is(err, txsource.ErrMismatch) && f.logger != nil {
			// A log-quiet caller's line names the txid, so it goes to debug
			// and spends no warning slot (internal/logquiet).
			if logquiet.Quiet(ctx) {
				f.logger.DebugContext(ctx, "spv: local tx folder bytes did not hash to requested txid", "source", "tx_folder", "txid", txid, "err", err)
			} else if f.folderWarn.allow(txid) {
				f.logger.Warn("spv: local tx folder bytes did not hash to requested txid", "source", "tx_folder", "txid", txid, "err", err)
			}
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if f.providers != nil {
		raw, _, err := f.providers.FetchRawTx(ctx, txid)
		if err != nil {
			return "", fmt.Errorf("no configured source had raw tx %s: %w", txid, err)
		}
		return hex.EncodeToString(raw), nil
	}
	return f.fetchRawTxFromWoCOnly(ctx, txid)
}

// fetchRawTxFromWoCOnly fetches the raw transaction hex from WhatsOnChain.
// This is the original, pre-[providers] single-source implementation,
// kept exactly as it was — reachable whenever no provider list has been
// wired via SetProviders (and folder didn't already answer).
func (f *ProofFetcher) fetchRawTxFromWoCOnly(ctx context.Context, txid string) (string, error) {
	url := f.wocBaseURL + "/tx/" + txid + "/hex"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", fmt.Errorf("HTTP request: %w", err)
	}
	resp, err := f.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("HTTP request: %w", err)
	}
	defer drainAndCloseBody(resp.Body)

	body, err := io.ReadAll(io.LimitReader(resp.Body, 10<<20))
	if err != nil {
		return "", fmt.Errorf("read response: %w", err)
	}
	if resp.StatusCode == http.StatusNotFound {
		return "", fmt.Errorf("transaction not found")
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("WoC returned %d: %s", resp.StatusCode, string(body))
	}
	return string(body), nil
}

// fetchMerkleProof gets a merkle proof for a confirmed tx.
// Tries ARC first (BRC-74 hex), falls back to WhatsOnChain TSC format.
// Returns (merkle_hex, source, err) — source is "arc" or "woc".
func (f *ProofFetcher) fetchMerkleProof(ctx context.Context, txid string, blockHeight uint32) (string, string, error) {
	if f.arcClient != nil {
		arcResp, err := f.arcClient.QueryStatusContext(ctx, txid)
		if err == nil && arcResp.MerklePath != "" {
			return arcResp.MerklePath, BEEFSourceARC, nil
		}
	}
	mp, err := f.fetchMerkleProofFromWoC(ctx, txid, blockHeight)
	if err != nil {
		return "", "", err
	}
	return mp, BEEFSourceWoC, nil
}

// tscProof is a single TSC merkle proof entry from WhatsOnChain.
type tscProof struct {
	Index  uint64   `json:"index"`
	TxOrID string   `json:"txOrId"`
	Target string   `json:"target"`
	Nodes  []string `json:"nodes"`
}

// fetchMerkleProofFromWoC fetches a TSC merkle proof from WhatsOnChain
// and converts it to BRC-74 hex format for BEEF construction.
func (f *ProofFetcher) fetchMerkleProofFromWoC(ctx context.Context, txid string, blockHeight uint32) (string, error) {
	url := f.wocBaseURL + "/tx/" + txid + "/proof/tsc"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", fmt.Errorf("WoC TSC request: %w", err)
	}
	resp, err := f.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("WoC TSC request: %w", err)
	}
	defer drainAndCloseBody(resp.Body)

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", fmt.Errorf("read WoC TSC response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("WoC TSC returned %d: %s", resp.StatusCode, string(body))
	}

	var proofs []tscProof
	if err := json.Unmarshal(body, &proofs); err != nil {
		return "", fmt.Errorf("parse TSC proof: %w", err)
	}
	if len(proofs) == 0 {
		return "", fmt.Errorf("no TSC proof returned for %s", txid)
	}

	proof := proofs[0]
	return buildMerklePathHex(blockHeight, proof.Index, txid, proof.Nodes)
}

// buildMerklePathHex converts a TSC-shaped proof (an index into the
// block's transactions, and the sibling hashes up from it — the same
// shape this file's own tscProof and internal/txsource.Proof share) into
// BRC-74 merkle path hex for the given block height. txidHex is always
// the txid actually requested, never whatever a provider's reply happens
// to echo back as its own "txOrId"/"TxOrID" field, since that value
// becomes the proof's own leaf hash. Used by fetchMerkleProofFromWoC
// (WhatsOnChain's own TSC reply); a provider-list proof goes through
// tscMerklePath directly, in checkProviderProof. A malformed node is an
// error, never a path element with a nil hash.
func buildMerklePathHex(blockHeight uint32, index uint64, txidHex string, nodes []string) (string, error) {
	path, err := tscMerklePath(index, txidHex, nodes)
	if err != nil {
		return "", err
	}
	mp := transaction.NewMerklePath(blockHeight, path)
	return hex.EncodeToString(mp.Bytes()), nil
}

// tscMerklePath builds the BRC-74 path levels for txidHex from a TSC
// (BRC-10) proof's index and nodes: level 0 holds the tx's own leaf and its
// sibling, and each level above holds one sibling. Every node must be
// exactly 64 hex characters (either case, as BRC-10 and the canonical
// TypeScript converter accept), or "*" where TSC allows it; anything else is
// an error naming the node's position, so a provider's malformed proof can
// never reach transaction.MerklePath.Bytes with a nil hash.
func tscMerklePath(index uint64, txidHex string, nodes []string) ([][]*transaction.PathElement, error) {
	txidHash, err := chainhash.NewHashFromHex(txidHex)
	if err != nil {
		return nil, fmt.Errorf("parse txid: %w", err)
	}
	if len(nodes) == 0 {
		return nil, errors.New("proof has no nodes")
	}

	path := make([][]*transaction.PathElement, len(nodes))
	offset := index
	for level, node := range nodes {
		sib, err := tscNodeToElement(node, offset^1)
		if err != nil {
			return nil, fmt.Errorf("proof node %d: %w", level, err)
		}
		if level == 0 {
			isTxid := true
			leaf := &transaction.PathElement{Offset: offset, Hash: txidHash, Txid: &isTxid}
			if offset < sib.Offset {
				path[0] = []*transaction.PathElement{leaf, sib}
			} else {
				path[0] = []*transaction.PathElement{sib, leaf}
			}
		} else {
			path[level] = []*transaction.PathElement{sib}
		}
		offset /= 2
	}
	return path, nil
}

// tscNodeToElement converts one TSC node (a display-order hash, or "*") into
// the path element for the sibling at sibOffset. "*" stands for a copy of
// the node being climbed, which Bitcoin's merkle rule only ever makes as the
// right-hand partner of a level's last node, so TSC allows it only when the
// sibling sits to the right (an odd sibOffset). The error text never quotes
// the node itself.
func tscNodeToElement(node string, sibOffset uint64) (*transaction.PathElement, error) {
	if node == "*" {
		if sibOffset%2 == 0 {
			return nil, errors.New(`"*" stands for a duplicate, which TSC allows only as a right-hand sibling`)
		}
		dup := true
		return &transaction.PathElement{Offset: sibOffset, Duplicate: &dup}, nil
	}
	if len(node) != 2*chainhash.HashSize {
		return nil, fmt.Errorf("node is %d characters, not 64 hex characters or \"*\"", len(node))
	}
	nodeBytes, err := hex.DecodeString(node)
	if err != nil {
		return nil, errors.New("node is not hex")
	}
	reverseBytes(nodeBytes)
	h, err := chainhash.NewHash(nodeBytes)
	if err != nil {
		return nil, fmt.Errorf("node: %w", err)
	}
	return &transaction.PathElement{Offset: sibOffset, Hash: h}, nil
}

func reverseBytes(b []byte) {
	for i, j := 0, len(b)-1; i < j; i, j = i+1, j-1 {
		b[i], b[j] = b[j], b[i]
	}
}

func drainAndCloseBody(body io.ReadCloser) {
	_, _ = io.CopyN(io.Discard, body, 64<<10)
	_ = body.Close()
}
