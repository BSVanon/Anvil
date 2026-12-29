package wallet

import (
	"bytes"
	"context"
	"errors"
	"fmt"

	"github.com/BSVanon/Anvil/internal/netguard"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
	"github.com/libsv/go-p2p/wire"
	"github.com/syndtr/goleveldb/leveldb"
)

var (
	// errHeadersBehind: the proof names a height above this node's header
	// tip, so it cannot be checked yet.
	errHeadersBehind = errors.New("the merkle proof is above the local header tip")
	// errProofRefused: the proof was read and checked, and it is wrong for
	// this txid at a height this node has, or it cannot be read at all.
	errProofRefused = errors.New("merkle proof refused")
	// errRootNotLocal is the refusal of a proof whose root is not the local
	// header root at its height: a proof in a block that left this node's
	// chain gets it.
	errRootNotLocal = fmt.Errorf("%w: the root is not the local header root", errProofRefused)
	// errProofUnavailable: no proof could be fetched upstream.
	errProofUnavailable = errors.New("no merkle proof could be fetched")
)

// proofHeaders is what checking a proof needs from this node's own
// proof-of-work header chain. *headers.Store satisfies it.
type proofHeaders interface {
	Tip() uint32
	IsValidRootForHeight(ctx context.Context, root *chainhash.Hash, height uint32) (bool, error)
	HeaderAtHeight(height uint32) ([]byte, error)
}

// storedPath answers from the local proof store. It returns nil, nil when the
// store holds no BEEF for the txid, or one whose subject has no merkle path
// (an unmined transaction). A stored BEEF that cannot be read or names
// another transaction, or a stored path that does not check against local
// headers (headers behind included), is an error: a stored proof is never
// dropped in favour of an upstream answer.
//
// Every error is counted as a bad stored proof and its class is logged at
// debug. The stored proof is never deleted or replaced here.
func (s *AnvilServices) storedPath(ctx context.Context, hash *chainhash.Hash, key string) (*wdk.MerklePathResult, error) {
	result, _, err := s.storedProof(ctx, hash, key)
	return result, err
}

// storedProof is storedPath with the proven transaction itself.
func (s *AnvilServices) storedProof(ctx context.Context, hash *chainhash.Hash, key string) (*wdk.MerklePathResult, *transaction.Transaction, error) {
	result, tx, err := s.readStoredProof(ctx, hash, key)
	if err != nil {
		s.badProofs.Add(1)
		s.logger.DebugContext(ctx, "wallet stored proof unusable", "error_class", netguard.ErrorClass(err))
		return nil, nil, err
	}
	return result, tx, nil
}

func (s *AnvilServices) readStoredProof(ctx context.Context, hash *chainhash.Hash, key string) (*wdk.MerklePathResult, *transaction.Transaction, error) {
	if s.proofStore == nil {
		return nil, nil, nil
	}
	beefBytes, err := s.proofStore.GetBEEF(key)
	if errors.Is(err, leveldb.ErrNotFound) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, hideCause("read the local proof store", err)
	}
	tx, err := subjectFromBEEF(beefBytes, hash)
	if err != nil {
		return nil, nil, fmt.Errorf("local proof: %w", err)
	}
	if tx.MerklePath == nil {
		return nil, nil, nil
	}
	result, err := verifiedPath(ctx, s.headerStore, hash, tx.MerklePath)
	if err != nil {
		return nil, nil, fmt.Errorf("local proof: %w", err)
	}
	return result, tx, nil
}

// badProofCount is the number of unusable stored proofs read so far.
func (s *AnvilServices) badProofCount() uint64 {
	if s == nil {
		return 0
	}
	return s.badProofs.Load()
}

// fetchedPath fetches a proof upstream and checks it. A failed fetch is
// errProofUnavailable; every other failure is the check's own error.
func (s *AnvilServices) fetchedPath(ctx context.Context, evidence chainEvidence, hash *chainhash.Hash, key string) (*wdk.MerklePathResult, error) {
	result, _, err := s.fetchedProof(ctx, evidence, hash, key)
	return result, err
}

// fetchedProof is fetchedPath with the proven transaction itself.
func (s *AnvilServices) fetchedProof(ctx context.Context, evidence chainEvidence, hash *chainhash.Hash, key string) (*wdk.MerklePathResult, *transaction.Transaction, error) {
	beefBytes, err := fetchProofBEEF(ctx, evidence, key)
	if err != nil {
		return nil, nil, err
	}
	tx, err := subjectFromBEEF(beefBytes, hash)
	if err != nil {
		return nil, nil, fmt.Errorf("fetched proof: %w", err)
	}
	result, err := verifiedPath(ctx, s.headerStore, hash, tx.MerklePath)
	if err != nil {
		return nil, nil, fmt.Errorf("fetched proof: %w", err)
	}
	return result, tx, nil
}

func fetchProofBEEF(ctx context.Context, evidence chainEvidence, key string) (beefBytes []byte, err error) {
	defer recoveredProof(&err)
	beefBytes, _, err = evidence.FetchBEEFQuiet(ctx, key)
	if err != nil {
		return nil, hideCause(errProofUnavailable.Error(), errProofUnavailable, err)
	}
	return beefBytes, nil
}

// subjectFromBEEF reads a BEEF's subject transaction and refuses one that is
// not the txid. A malformed BEEF is a refusal, never a panic.
func subjectFromBEEF(beefBytes []byte, hash *chainhash.Hash) (tx *transaction.Transaction, err error) {
	defer recoveredProof(&err)
	tx, err = transaction.NewTransactionFromBEEF(beefBytes)
	if err != nil {
		return nil, fmt.Errorf("%w: the BEEF cannot be parsed", errProofRefused)
	}
	if !tx.TxID().Equal(*hash) {
		return nil, fmt.Errorf("%w: the BEEF subject is a different transaction", errProofRefused)
	}
	return tx, nil
}

// verifiedPath applies the canonical toolbox check against this node's own
// proof-of-work headers: the path's level 0 holds the txid, its height is
// at or below the local tip, its computed root is the root of the local
// header at that height, and that header read back still carries the root.
// The result names the block from local headers. A malformed path is a
// refusal, never a panic.
func verifiedPath(ctx context.Context, hdrs proofHeaders, hash *chainhash.Hash, path *transaction.MerklePath) (result *wdk.MerklePathResult, err error) {
	defer recoveredProof(&err)
	if path == nil {
		return nil, fmt.Errorf("%w: no merkle path", errProofRefused)
	}
	root, err := path.ComputeRoot(hash)
	if err != nil {
		return nil, fmt.Errorf("%w: the path does not prove the txid", errProofRefused)
	}
	if path.BlockHeight > hdrs.Tip() {
		return nil, errHeadersBehind
	}
	valid, err := hdrs.IsValidRootForHeight(ctx, root, path.BlockHeight)
	if err != nil {
		return nil, hideCause("check the merkle root against local headers", err)
	}
	if !valid {
		return nil, fmt.Errorf("%w at height %d", errRootNotLocal, path.BlockHeight)
	}
	raw, err := hdrs.HeaderAtHeight(path.BlockHeight)
	if err != nil {
		return nil, hideCause("read back the local header", err)
	}
	var header wire.BlockHeader
	if err := header.Deserialize(bytes.NewReader(raw)); err != nil {
		return nil, hideCause("read back the local header", err)
	}
	if !bytes.Equal(header.MerkleRoot[:], root[:]) {
		return nil, fmt.Errorf("%w: the local header at height %d changed while it was read", errProofRefused, path.BlockHeight)
	}
	blockHash := header.BlockHash()
	return &wdk.MerklePathResult{
		Name:       "anvil",
		MerklePath: path,
		BlockHeader: &wdk.MerklePathBlockHeader{
			Height: path.BlockHeight, MerkleRoot: root.String(), Hash: blockHash.String(),
		},
	}, nil
}
