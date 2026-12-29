package spv

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"github.com/BSVanon/Anvil/internal/netguard"
	"github.com/BSVanon/Anvil/internal/txsource"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
	p2pchainhash "github.com/libsv/go-p2p/chaincfg/chainhash"
)

// checkProviderProof decides whether one provider's proof for txid can be
// used, and if so returns its height and its BRC-74 merkle path hex. It is
// fetchHeightAndProofWithProviders' try function for
// txsource.Providers.FetchProofEach, so an error here passes this provider's
// proof over and the next provider is asked. A proof is used only when all
// three hold:
//
//  1. it converts cleanly (tscMerklePath: every node 64 hex characters, or
//     "*" where TSC allows it);
//  2. its height is resolved, from its block-hash target through this
//     node's own HeightForHash, or from knownHeight, the height ARC or
//     WhatsOnChain already gave (0: none). A provider's own say-so is never
//     a height;
//  3. the merkle root it computes for txid is this node's own header root
//     at that height.
//
// When the target's height and knownHeight differ, each is checked in that
// order and the first whose root matches is used. Nothing here replaces the
// SPV verification every consumer still runs on the BEEF built from the
// returned path. The error text names which test failed and never quotes
// the provider's reply or a local header-read error (logged at debug level
// instead), since GET /tx/{txid}/beef hands it to the client.
func (f *ProofFetcher) checkProviderProof(txid string, proof txsource.Proof, knownHeight uint32) (uint32, string, error) {
	if f.headerLookup == nil {
		return 0, "", errors.New("no header chain is wired to check it against")
	}
	path, err := tscMerklePath(proof.Index, txid, proof.Nodes)
	if err != nil {
		return 0, "", fmt.Errorf("malformed proof: %w", err)
	}
	heights, unresolved := f.proofHeights(proof, knownHeight)
	if len(heights) == 0 {
		return 0, "", errors.New(unresolved)
	}

	// Compute the root from the path exactly as buildBEEF will read it back
	// (NewMerklePathFromHex sorts each level), so the hex returned is the
	// path whose root was checked.
	mp, err := transaction.NewMerklePathFromHex(hex.EncodeToString(transaction.NewMerklePath(0, path).Bytes()))
	if err != nil {
		return 0, "", fmt.Errorf("malformed proof: %w", err)
	}
	txidHash, err := chainhash.NewHashFromHex(txid)
	if err != nil {
		return 0, "", fmt.Errorf("parse txid: %w", err)
	}
	root, err := mp.ComputeRoot(txidHash)
	if err != nil {
		return 0, "", fmt.Errorf("malformed proof: %w", err)
	}

	checked := make([]string, 0, len(heights))
	for _, h := range heights {
		ok, err := f.headerLookup.IsValidRootForHeight(context.Background(), root, h)
		if err != nil {
			f.debug("spv: could not read this node's header root to check a provider proof",
				"provider", proof.Source, "height", h, "code", "header_unreadable", "error_class", netguard.ErrorClass(err))
			checked = append(checked, fmt.Sprintf("%d (header unreadable)", h))
			continue
		}
		if ok {
			mp.BlockHeight = h
			return h, mp.Hex(), nil
		}
		checked = append(checked, fmt.Sprint(h))
	}
	return 0, "", fmt.Errorf("merkle root does not match this node's headers at height %s", strings.Join(checked, ", "))
}

// proofHeights lists the heights proof may be checked at: its block-hash
// target's height in this node's own headers first, then knownHeight when
// that is set and different. With none, the second result says precisely
// why the height is unresolved.
func (f *ProofFetcher) proofHeights(proof txsource.Proof, knownHeight uint32) ([]uint32, string) {
	var heights []uint32
	if proof.TargetIsHash {
		if h, ok := f.targetHeight(proof); ok {
			heights = append(heights, h)
		}
	}
	if knownHeight > 0 && (len(heights) == 0 || heights[0] != knownHeight) {
		heights = append(heights, knownHeight)
	}
	if len(heights) > 0 {
		return heights, ""
	}
	if proof.TargetIsHash {
		return nil, "height unresolved: this node's headers do not hold the block the proof names, and neither ARC nor WhatsOnChain gave a confirmed height"
	}
	return nil, "height unresolved: the proof's target is a merkle root, not a block hash, and neither ARC nor WhatsOnChain gave a confirmed height"
}

// targetHeight resolves proof's block-hash target through this node's own
// headers. A target that is not exactly 64 hex characters, or a block these
// headers do not hold, gives no height.
func (f *ProofFetcher) targetHeight(proof txsource.Proof) (uint32, bool) {
	if len(proof.TargetHash) != 2*p2pchainhash.HashSize {
		return 0, false
	}
	if _, err := hex.DecodeString(proof.TargetHash); err != nil {
		return 0, false
	}
	hash, err := p2pchainhash.NewHashFromStr(proof.TargetHash)
	if err != nil {
		return 0, false
	}
	h, err := f.headerLookup.HeightForHash(hash)
	if err != nil {
		f.debug("spv: a provider proof's block hash is not in this node's headers",
			"provider", proof.Source, "code", "header_unavailable", "error_class", netguard.ErrorClass(err))
		return 0, false
	}
	return h, true
}

func (f *ProofFetcher) debug(msg string, args ...any) {
	if f.logger != nil {
		f.logger.Debug(msg, args...)
	}
}
