package spv

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"

	"github.com/BSVanon/Anvil/internal/txsource"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
	p2pchainhash "github.com/libsv/go-p2p/chaincfg/chainhash"
)

// This file holds every raw-transaction and merkle-proof fetch/convert
// function for ProofFetcher: the original, untouched ARC+WhatsOnChain-only
// functions (fetchRawTxFromWoCOnly, fetchMerkleProof,
// fetchMerkleProofFromWoC and the TSC-to-BRC74 conversion machinery below
// them), plus the local-folder/provider-list dispatch and fallback that
// runs ahead of them once SetTxFolder/SetProviders (and, for the
// last-resort height lookup, SetHeaderLookup) have been wired. Every
// existing caller of NewProofFetcher that never calls any of those
// setters keeps behaving exactly as before these fields existed.
// fetcher.go holds ProofFetcher's identity, construction, and its two
// top-level public operations (FetchBEEF, TxStatus).

// fetchHeightAndProof resolves a confirmed tx's block height and merkle
// path together. Height always starts from fetchBlockHeight (ARC, then
// WhatsOnChain — unchanged). With no provider list configured, this is
// exactly FetchBEEF's original steps 3 and 4: a height-lookup failure or
// a definitive "unconfirmed" both stop here, and the proof comes from
// fetchMerkleProof (ARC, then WhatsOnChain's TSC endpoint), untouched.
// With a provider list configured, a height-lookup failure (as opposed to
// a confirmed "unconfirmed" — WhatsOnChain being unreachable is the
// motivating case here) no longer stops things: see
// fetchHeightAndProofWithProviders.
func (f *ProofFetcher) fetchHeightAndProof(txid string) (uint32, string, string, error) {
	blockHeight, heightErr := f.fetchBlockHeight(txid)

	if f.providers == nil {
		if heightErr != nil {
			return 0, "", "", fmt.Errorf("tx not confirmed or height unknown: %w", heightErr)
		}
		if blockHeight == 0 {
			return 0, "", "", fmt.Errorf("tx %s is unconfirmed — no merkle proof available", txid)
		}
		merkleHex, source, err := f.fetchMerkleProof(txid, blockHeight)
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

	return f.fetchHeightAndProofWithProviders(txid, blockHeight)
}

// fetchHeightAndProofWithProviders is fetchHeightAndProof's path once
// SetProviders has been wired. blockHeight is whatever fetchBlockHeight
// already resolved — possibly 0, when ARC and WhatsOnChain's tx-info
// endpoint both failed or were unreachable. ARC's own merkle path is
// still tried first, exactly as fetchMerkleProof already does; only then
// does the provider list get a turn, for both the proof and, when the
// height is still unknown, a last-resort height lookup against this
// node's own headers (SetHeaderLookup) from the proof's own target hash —
// never trusted from the provider outright. Whatever height is used here
// is still checked by the existing SPV verification path once a BEEF is
// built from the returned merkle path (internal/api's
// fetchedBEEFVerified / fetchedBEEFSPVVerified), so a wrong height, or a
// provider's proof for the wrong block outright, simply fails there and
// is never cached or served — this function does not itself verify
// anything.
func (f *ProofFetcher) fetchHeightAndProofWithProviders(txid string, blockHeight uint32) (uint32, string, string, error) {
	if f.arcClient != nil {
		arcResp, err := f.arcClient.QueryStatus(txid)
		if err == nil && arcResp.MerklePath != "" {
			return blockHeight, arcResp.MerklePath, BEEFSourceARC, nil
		}
	}

	proof, err := f.providers.FetchProof(txid)
	if err != nil {
		return 0, "", "", fmt.Errorf("fetch merkle proof: %w", err)
	}

	if blockHeight == 0 {
		resolved, herr := f.heightFromProofTarget(proof)
		if herr != nil && f.logger != nil {
			f.logger.Warn("spv: could not resolve height from provider proof target",
				"txid", txid, "provider", proof.Source, "err", herr)
		}
		blockHeight = resolved
		if blockHeight == 0 {
			return 0, "", "", fmt.Errorf("tx %s is unconfirmed — no merkle proof available", txid)
		}
	}

	merkleHex, err := buildMerklePathHex(blockHeight, proof.Index, txid, proof.Nodes)
	if err != nil {
		return 0, "", "", fmt.Errorf("build merkle path from %s proof: %w", proof.Source, err)
	}
	return blockHeight, merkleHex, proof.Source, nil
}

// heightFromProofTarget resolves a confirmed height from a fallback
// provider's proof target, via this node's own header store
// (SetHeaderLookup) — never from the provider's say-so directly. Returns
// (0, nil), not an error, when the proof's target isn't a block hash
// (BananaBlocks' target is a merkle root; see
// internal/txsource.Proof.TargetIsHash) or when no header lookup was ever
// wired: both are ordinary "can't try this" cases, not failures.
func (f *ProofFetcher) heightFromProofTarget(proof *txsource.Proof) (uint32, error) {
	if !proof.TargetIsHash || proof.TargetHash == "" || f.headerLookup == nil {
		return 0, nil
	}
	hash, err := p2pchainhash.NewHashFromStr(proof.TargetHash)
	if err != nil {
		return 0, fmt.Errorf("parse proof target hash: %w", err)
	}
	return f.headerLookup.HeightForHash(hash)
}

// fetchRawTx gets the raw transaction hex. Tries, in order: the local tx
// folder (if SetTxFolder was called), then the configured provider list
// (if SetProviders was called), falling back to the original
// WhatsOnChain-only path (fetchRawTxFromWoCOnly) when neither is wired —
// so every existing caller of NewProofFetcher that never calls either
// setter keeps behaving exactly as before this field existed.
func (f *ProofFetcher) fetchRawTx(txid string) (string, error) {
	if f.folder != nil {
		raw, err := f.folder.FetchRawTx(txid)
		if err == nil {
			return hex.EncodeToString(raw), nil
		}
		if errors.Is(err, txsource.ErrMismatch) && f.logger != nil {
			f.logger.Warn("spv: local tx folder bytes did not hash to requested txid", "txid", txid, "err", err)
		}
	}
	if f.providers != nil {
		raw, _, err := f.providers.FetchRawTx(txid)
		if err != nil {
			return "", fmt.Errorf("no configured source had raw tx %s: %w", txid, err)
		}
		return hex.EncodeToString(raw), nil
	}
	return f.fetchRawTxFromWoCOnly(txid)
}

// fetchRawTxFromWoCOnly fetches the raw transaction hex from WhatsOnChain.
// This is the original, pre-[providers] single-source implementation,
// kept exactly as it was — reachable whenever no provider list has been
// wired via SetProviders (and folder didn't already answer).
func (f *ProofFetcher) fetchRawTxFromWoCOnly(txid string) (string, error) {
	url := f.wocBaseURL + "/tx/" + txid + "/hex"
	resp, err := f.httpClient.Get(url)
	if err != nil {
		return "", fmt.Errorf("HTTP request: %w", err)
	}
	defer resp.Body.Close()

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
func (f *ProofFetcher) fetchMerkleProof(txid string, blockHeight uint32) (string, string, error) {
	if f.arcClient != nil {
		arcResp, err := f.arcClient.QueryStatus(txid)
		if err == nil && arcResp.MerklePath != "" {
			return arcResp.MerklePath, BEEFSourceARC, nil
		}
	}
	mp, err := f.fetchMerkleProofFromWoC(txid, blockHeight)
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
func (f *ProofFetcher) fetchMerkleProofFromWoC(txid string, blockHeight uint32) (string, error) {
	url := f.wocBaseURL + "/tx/" + txid + "/proof/tsc"
	resp, err := f.httpClient.Get(url)
	if err != nil {
		return "", fmt.Errorf("WoC TSC request: %w", err)
	}
	defer resp.Body.Close()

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
// becomes the proof's own leaf hash. Shared by fetchMerkleProofFromWoC
// (WhatsOnChain's own TSC reply) and fetchHeightAndProofWithProviders
// above (internal/txsource.Providers' already-normalized Proof), so both
// produce BRC-74 bytes from the same math.
func buildMerklePathHex(blockHeight uint32, index uint64, txidHex string, nodes []string) (string, error) {
	txidHash, err := chainhash.NewHashFromHex(txidHex)
	if err != nil {
		return "", fmt.Errorf("parse txid: %w", err)
	}

	treeHeight := len(nodes)
	path := make([][]*transaction.PathElement, treeHeight)
	offset := index

	for level := 0; level < treeHeight; level++ {
		sibOffset := offset ^ 1

		if level == 0 {
			isTrue := true
			var elements []*transaction.PathElement
			if offset < sibOffset {
				elements = append(elements, &transaction.PathElement{
					Offset: offset, Hash: txidHash, Txid: &isTrue,
				})
				elements = append(elements, tscNodeToElement(nodes[0], sibOffset))
			} else {
				elements = append(elements, tscNodeToElement(nodes[0], sibOffset))
				elements = append(elements, &transaction.PathElement{
					Offset: offset, Hash: txidHash, Txid: &isTrue,
				})
			}
			path[0] = elements
		} else {
			path[level] = []*transaction.PathElement{
				tscNodeToElement(nodes[level], sibOffset),
			}
		}
		offset = offset / 2
	}

	mp := transaction.NewMerklePath(blockHeight, path)
	return hex.EncodeToString(mp.Bytes()), nil
}

// tscNodeToElement converts a TSC node hash (or "*" duplicate) to a PathElement.
func tscNodeToElement(node string, offset uint64) *transaction.PathElement {
	if node == "*" {
		dup := true
		return &transaction.PathElement{Offset: offset, Duplicate: &dup}
	}
	nodeBytes, _ := hex.DecodeString(node)
	reverseBytes(nodeBytes)
	h, _ := chainhash.NewHash(nodeBytes)
	return &transaction.PathElement{Offset: offset, Hash: h}
}

func reverseBytes(b []byte) {
	for i, j := 0, len(b)-1; i < j; i, j = i+1, j-1 {
		b[i], b[j] = b[j], b[i]
	}
}
