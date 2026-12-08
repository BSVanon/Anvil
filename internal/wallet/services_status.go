package wallet

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"github.com/BSVanon/Anvil/internal/spv"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
	"github.com/syndtr/goleveldb/leveldb"
)

// walletStatusTxIDLimit caps one GetStatusForTxIDs call. It is the canonical
// TypeScript toolbox's status batch limit. A larger call is refused rather
// than split, so one call never fans out into unbounded upstream probes.
const walletStatusTxIDLimit = 20

// chainEvidence is the node's upstream view of a transaction: a status probe
// and a proof fetcher. *spv.ProofFetcher satisfies it.
//
// TxStatusContext answers Found=false with a nil error only when the sources
// it asked positively do not know the txid; an upstream failure is an error.
// FetchBEEF's proof is not checked against this node's headers: the wallet
// checks it here before any use.
type chainEvidence interface {
	TxStatusContext(ctx context.Context, txid string) (*spv.TxStatusResult, error)
	FetchBEEF(txid string) ([]byte, string, error)
}

type chainEvidenceSlot struct{ source chainEvidence }

// SetChainEvidence gives the wallet's services the node's upstream status
// probe and proof fetcher. Until it is set, MerklePath and GetStatusForTxIDs
// answer only from proofs this node holds and are otherwise an error. It is
// safe to call while the wallet's background tasks run; nil removes it.
func (nw *NodeWallet) SetChainEvidence(fetcher *spv.ProofFetcher) {
	if nw == nil || nw.services == nil {
		return
	}
	if fetcher == nil {
		nw.services.setChainEvidence(nil)
		return
	}
	nw.services.setChainEvidence(fetcher)
}

func (s *AnvilServices) setChainEvidence(source chainEvidence) {
	if source == nil {
		s.evidence.Store(nil)
		return
	}
	s.evidence.Store(&chainEvidenceSlot{source: source})
}

func (s *AnvilServices) evidenceSource() chainEvidence {
	if slot := s.evidence.Load(); slot != nil {
		return slot.source
	}
	return nil
}

// MerklePath answers a txid's merkle proof, checked against this node's own
// headers: a proof this node holds first, otherwise one fetched upstream.
// wdk.ErrNotFoundError is returned only on a positive answer that no proof
// exists: the sources asked do not know the txid, or they see it unmined
// with no block named. Every other failure is an error, never not-found.
func (s *AnvilServices) MerklePath(ctx context.Context, txid string) (*wdk.MerklePathResult, error) {
	hash, key, err := walletTxID(txid)
	if err != nil {
		return nil, err
	}
	if result, err := s.storedPath(ctx, hash, key); err != nil || result != nil {
		return result, err
	}
	evidence := s.evidenceSource()
	seen, err := probeTx(ctx, evidence, key)
	if err != nil {
		return nil, fmt.Errorf("merkle path for %s: %w", key, err)
	}
	if !seen.Found || (!seen.Mined && !seen.BlockEvidence) {
		return nil, fmt.Errorf("merkle path for %s: %w", key, wdk.ErrNotFoundError)
	}
	return s.fetchedPath(ctx, evidence, hash, key)
}

// GetStatusForTxIDs reports each txid as "mined" with its depth when a proof
// checked against this node's headers exists, "known" with depth 0 when an
// upstream source sees it, and "unknown" only when the sources asked
// positively do not know it. Any other outcome for any txid fails the whole
// call, so a fault never reads as "unknown".
func (s *AnvilServices) GetStatusForTxIDs(ctx context.Context, txIDs []string) (*wdk.GetStatusForTxIDsResult, error) {
	if len(txIDs) > walletStatusTxIDLimit {
		return nil, fmt.Errorf("status query for %d txids exceeds the limit of %d", len(txIDs), walletStatusTxIDLimit)
	}
	details := make([]wdk.TxStatusDetail, 0, len(txIDs))
	for _, txid := range txIDs {
		detail, err := s.txStatusDetail(ctx, txid)
		if err != nil {
			return nil, err
		}
		details = append(details, detail)
	}
	return &wdk.GetStatusForTxIDsResult{Name: "anvil", Status: wdk.GetStatusSuccess, Results: details}, nil
}

func (s *AnvilServices) txStatusDetail(ctx context.Context, txid string) (wdk.TxStatusDetail, error) {
	detail := wdk.TxStatusDetail{TxID: txid}
	hash, key, err := walletTxID(txid)
	if err != nil {
		return detail, err
	}
	proof, err := s.storedPath(ctx, hash, key)
	if err != nil {
		return detail, err
	}
	if proof == nil {
		evidence := s.evidenceSource()
		seen, err := probeTx(ctx, evidence, key)
		if err != nil {
			return detail, fmt.Errorf("status for %s: %w", key, err)
		}
		if !seen.Found {
			detail.Status = wdk.ResultStatusForTxIDNotFound.String()
			return detail, nil
		}
		if seen.Mined || seen.BlockEvidence {
			// A mined answer counts as mined only with a proof that checks;
			// without one the tx is just known to be on the network.
			if proof, err = s.fetchedPath(ctx, evidence, hash, key); err != nil {
				s.logger.DebugContext(ctx, "wallet status: mined answer without a usable proof", "txid", key, "error", err)
			}
		}
		if proof == nil {
			depth := 0
			detail.Status, detail.Depth = wdk.ResultStatusForTxIDKnown.String(), &depth
			return detail, nil
		}
	}
	depth := s.depthAt(proof.BlockHeader.Height)
	detail.Status, detail.Depth = wdk.ResultStatusForTxIDMined.String(), &depth
	return detail, nil
}

// depthAt is the confirmation count of a block at height: 1 at the tip.
func (s *AnvilServices) depthAt(height uint32) int {
	depth := int64(s.headerStore.Tip()) - int64(height) + 1
	if depth < 1 {
		depth = 1
	}
	return int(depth)
}

// walletTxID parses a txid as display hex. The proof store keys lowercase.
func walletTxID(txid string) (*chainhash.Hash, string, error) {
	key := strings.ToLower(txid)
	if len(key) != chainhash.MaxHashStringSize {
		return nil, "", errors.New("invalid txid: want 64 hex characters")
	}
	if _, err := hex.DecodeString(key); err != nil {
		return nil, "", errors.New("invalid txid: want 64 hex characters")
	}
	hash, err := chainhash.NewHashFromHex(key)
	if err != nil {
		return nil, "", fmt.Errorf("invalid txid: %w", err)
	}
	return hash, key, nil
}

// probeTx asks the upstream sources about a txid. No source, a fault, or an
// empty answer is an error.
func probeTx(ctx context.Context, evidence chainEvidence, key string) (*spv.TxStatusResult, error) {
	if evidence == nil {
		return nil, errors.New("no chain evidence source")
	}
	seen, err := evidence.TxStatusContext(ctx, key)
	if err != nil {
		return nil, fmt.Errorf("status probe: %w", err)
	}
	if seen == nil {
		return nil, errors.New("status probe gave no answer")
	}
	return seen, nil
}

// storedPath answers from the local proof store: a verified proof, or nil
// when it holds none usable. Only a store read fault is an error. A stored
// BEEF whose proof does not check (an unmined subject, headers behind, or a
// forged root) proves nothing either way, so upstream evidence decides.
func (s *AnvilServices) storedPath(ctx context.Context, hash *chainhash.Hash, key string) (*wdk.MerklePathResult, error) {
	if s.proofStore == nil {
		return nil, nil
	}
	beefBytes, err := s.proofStore.GetBEEF(key)
	if errors.Is(err, leveldb.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read local proof for %s: %w", key, err)
	}
	result, err := s.pathFromBEEF(ctx, beefBytes, hash)
	if err != nil {
		s.logger.DebugContext(ctx, "wallet services: local proof not usable", "txid", key, "error", err)
		return nil, nil
	}
	return result, nil
}

func (s *AnvilServices) fetchedPath(ctx context.Context, evidence chainEvidence, hash *chainhash.Hash, key string) (*wdk.MerklePathResult, error) {
	beefBytes, _, err := evidence.FetchBEEF(key)
	if err != nil {
		return nil, fmt.Errorf("fetch proof for %s: %w", key, err)
	}
	result, err := s.pathFromBEEF(ctx, beefBytes, hash)
	if err != nil {
		return nil, fmt.Errorf("fetched proof for %s refused: %w", key, err)
	}
	return result, nil
}

// pathFromBEEF reads the subject's merkle path out of a BEEF and verifies
// it. A malformed BEEF or path is an error, never a panic.
func (s *AnvilServices) pathFromBEEF(ctx context.Context, beefBytes []byte, hash *chainhash.Hash) (result *wdk.MerklePathResult, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			result, err = nil, fmt.Errorf("unreadable BEEF: %s", boundedWalletAnswer(fmt.Sprint(recovered)))
		}
	}()
	tx, err := transaction.NewTransactionFromBEEF(beefBytes)
	if err != nil {
		return nil, fmt.Errorf("parse BEEF: %w", err)
	}
	if !tx.TxID().Equal(*hash) {
		return nil, errors.New("BEEF subject is a different transaction")
	}
	return s.verifiedPath(ctx, hash, tx.MerklePath)
}

// verifiedPath applies the canonical toolbox check against this node's own
// proof-of-work headers: the path's level 0 holds the txid, its computed root
// is the root of the local header at the path's height, and that header read
// back still carries the root. The result names the block from local headers.
func (s *AnvilServices) verifiedPath(ctx context.Context, hash *chainhash.Hash, path *transaction.MerklePath) (*wdk.MerklePathResult, error) {
	if path == nil {
		return nil, errors.New("no merkle path")
	}
	root, err := path.ComputeRoot(hash)
	if err != nil {
		return nil, fmt.Errorf("merkle path does not prove the txid: %w", err)
	}
	valid, err := s.headerStore.IsValidRootForHeight(ctx, root, path.BlockHeight)
	if err != nil {
		return nil, fmt.Errorf("check merkle root at height %d: %w", path.BlockHeight, err)
	}
	if !valid {
		return nil, fmt.Errorf("merkle root %s is not the local header root at height %d", root, path.BlockHeight)
	}
	header, err := s.ChainHeaderByHeight(ctx, path.BlockHeight)
	if err != nil {
		return nil, err
	}
	if header.MerkleRoot != root.String() {
		return nil, fmt.Errorf("local header at height %d changed while it was read", path.BlockHeight)
	}
	return &wdk.MerklePathResult{
		Name:       "anvil",
		MerklePath: path,
		BlockHeader: &wdk.MerklePathBlockHeader{
			Height: path.BlockHeight, MerkleRoot: root.String(), Hash: header.Hash,
		},
	}, nil
}
