package wallet

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/BSVanon/Anvil/internal/spv"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

// walletStatusTxIDLimit caps one GetStatusForTxIDs call. It is the canonical
// TypeScript toolbox's status batch limit. A larger call is refused rather
// than split, so one call never fans out into unbounded upstream probes.
//
// The toolbox's SynchronizeTransactionStatuses passes up to 1000 txids per
// call (go-wallet-toolbox v0.192.3 synchronize_tx_statuses.go:331-339), so it
// must never be wired to these services without chunking: as it stands every
// such call would be refused.
//
// The toolbox's UnFail path (process_unfail.go:80-97) reads a not-found from
// these services as grounds to mark a transaction invalid and recreate its
// spent outputs. It must stay unwired: "unknown" here is an upstream answer,
// not proof that no other transaction spent the inputs.
const walletStatusTxIDLimit = 20

// errStatusUnsettled is the answer when no source sees a transaction and not
// every source positively does not know it.
var errStatusUnsettled = errors.New("the probe sources did not settle whether the transaction exists")

// chainEvidence is the node's upstream view of a transaction: each probe
// source's own answer, and a proof fetcher. *spv.ProofFetcher satisfies it.
//
// ProbeTxSources reports a source's fault as that source's Err and a positive
// not-found as Found=false with a nil Err. FetchBEEFQuiet's proof is not
// checked against this node's headers: the wallet checks it before any use.
type chainEvidence interface {
	ProbeTxSources(ctx context.Context, txid string) []spv.TxSourceAnswer
	FetchBEEFQuiet(ctx context.Context, txid string) ([]byte, string, error)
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
// headers: a proof this node holds first, otherwise one fetched upstream when
// a source names a block for the txid. wdk.ErrNotFoundError is returned only
// when every source answered and none names a block: each positively does not
// know the txid, or sees it unmined. Every other outcome is an error, never
// not-found, and a fetched proof that cannot be checked is an error too.
func (s *AnvilServices) MerklePath(ctx context.Context, txid string) (*wdk.MerklePathResult, error) {
	hash, key, err := walletTxID(txid)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("merkle path: %w", err)
	}
	if result, err := s.storedPath(ctx, hash, key); err != nil || result != nil {
		return result, err
	}
	evidence := s.evidenceSource()
	view, err := probeUpstream(ctx, evidence, key)
	if err != nil {
		return nil, fmt.Errorf("merkle path: %w", err)
	}
	if view.block {
		result, err := s.fetchedPath(ctx, evidence, hash, key)
		if err != nil {
			return nil, fmt.Errorf("merkle path: %w", err)
		}
		return result, nil
	}
	if view.unsettled {
		return nil, fmt.Errorf("merkle path: %w", errStatusUnsettled)
	}
	return nil, fmt.Errorf("merkle path: %w", wdk.ErrNotFoundError)
}

// GetStatusForTxIDs reports each txid as "mined" with its depth when a proof
// checked against this node's headers exists, "known" with depth 0 when an
// upstream source sights it in a mempool or a block, and "unknown" only when
// every probe source positively does not know it. A status override, when
// set, answers first. A txid whose stored proof cannot be used answers
// "known" with no depth, alone (badStoredProofAnswer). Any other outcome for
// any txid fails the whole call, so a fault never reads as "unknown". An
// empty list is an error, as in the canonical Go toolbox.
func (s *AnvilServices) GetStatusForTxIDs(ctx context.Context, txIDs []string) (*wdk.GetStatusForTxIDsResult, error) {
	if len(txIDs) == 0 {
		return nil, errors.New("no txIDs provided")
	}
	if len(txIDs) > walletStatusTxIDLimit {
		return nil, fmt.Errorf("status query for %d txids exceeds the limit of %d", len(txIDs), walletStatusTxIDLimit)
	}
	type statusKey struct {
		hash *chainhash.Hash
		key  string
	}
	keys := make([]statusKey, 0, len(txIDs))
	for _, txid := range txIDs {
		hash, key, err := walletTxID(txid)
		if err != nil {
			return nil, err
		}
		keys = append(keys, statusKey{hash: hash, key: key})
	}
	details := make([]wdk.TxStatusDetail, 0, len(keys))
	for _, k := range keys {
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("status query: %w", err)
		}
		detail, err := s.txStatusDetail(ctx, k.hash, k.key)
		if err != nil {
			return nil, err
		}
		details = append(details, detail)
	}
	return &wdk.GetStatusForTxIDsResult{Name: "anvil", Status: wdk.GetStatusSuccess, Results: details}, nil
}

// txStatusDetail answers one validated, lowercase txid. The status override
// is consulted first, before any upstream probe (services_override.go).
func (s *AnvilServices) txStatusDetail(ctx context.Context, hash *chainhash.Hash, key string) (wdk.TxStatusDetail, error) {
	detail := wdk.TxStatusDetail{TxID: key}
	if verdict, ok := heldConflictStatus(ctx, key); ok {
		return verdict, nil
	}
	if verdict, ok, err := s.overrideAnswer(ctx, hash, key); err != nil {
		return detail, fmt.Errorf("status: %w", err)
	} else if ok {
		return verdict, nil
	}
	proof, err := s.storedPath(ctx, hash, key)
	if err != nil {
		return badStoredProofAnswer(key), nil
	}
	if proof != nil {
		return s.minedDetail(key, proof), nil
	}
	evidence := s.evidenceSource()
	view, err := probeUpstream(ctx, evidence, key)
	if err != nil {
		return detail, fmt.Errorf("status: %w", err)
	}
	if view.block {
		proof, err := s.fetchedPath(ctx, evidence, hash, key)
		switch {
		case err == nil:
			return s.minedDetail(key, proof), nil
		case errors.Is(err, errProofUnavailable), errors.Is(err, errHeadersBehind):
			// No proof to check yet: the sightings alone decide below.
			s.logger.DebugContext(ctx, "wallet status: block named upstream without a checkable proof yet")
		default:
			// A proof that fails the check at a height this node has is
			// refused outright; it never counts as "known".
			return detail, fmt.Errorf("status: %w", err)
		}
	}
	switch {
	case view.seen:
		depth := 0
		detail.Status, detail.Depth = wdk.ResultStatusForTxIDKnown.String(), &depth
		return detail, nil
	case view.unsettled:
		return detail, fmt.Errorf("status: %w", errStatusUnsettled)
	default:
		detail.Status = wdk.ResultStatusForTxIDNotFound.String()
		return detail, nil
	}
}

// badStoredProofAnswer is the answer for a txid whose stored proof cannot be
// used (storedPath counted it): "known" with no depth, for that txid alone.
// Never "unknown", which could let a real transaction be failed, and never
// "mined", which would trust a proof that failed the check. The other txids
// of the call are answered as usual.
//
// What the toolbox does with it. Its double-spend re-check
// (confirmDoubleSpends, process_confirm_double_spends.go) reads any answer
// but "unknown" as known to the network and promotes the doubted post to a
// success: it does not merely keep the tx, it records the broadcast as
// accepted. A call that errors is asked again, up to three times, and a tx
// still unanswered is then failed on the post's double-spend evidence. The
// confirmation-depth filter skips an answer with no depth
// (synchronize_tx_statuses.go; this node runs no monitor, so that task does
// not run here).
//
// That re-check is reached in two ways, and neither can reach this answer
// for a doubted tx today:
//   - (a) the reconciler's own failure (applyDead, an external DOUBLE_SPEND
//     status update) asks about T alone, and the verdict cache holds
//     "unknown" for T before the call, answered by the status override,
//     which runs before storedPath (overrideAnswer; it reaches storedPath only
//     for a "mined" verdict). TestStatusOverrideWinsOverProbe pins the order;
//   - (b) a post this node makes for the wallet (PostFromBEEF) never reports
//     a double spend: no result carries DoubleSpend or CompetingTxs, so the
//     toolbox never aggregates one as doubleSpend and never re-checks it.
//     TestPostFromBEEFNeverReportsADoubleSpend pins that.
//
// So a stored proof that cannot be read, read as "known" here, never turns a
// doubted post into a success. Should either protection go, it could: keep
// both, or answer such a txid with an error instead.
func badStoredProofAnswer(key string) wdk.TxStatusDetail {
	return wdk.TxStatusDetail{TxID: key, Status: wdk.ResultStatusForTxIDKnown.String()}
}

func (s *AnvilServices) minedDetail(key string, proof *wdk.MerklePathResult) wdk.TxStatusDetail {
	depth := s.depthAt(proof.BlockHeader.Height)
	return wdk.TxStatusDetail{TxID: key, Status: wdk.ResultStatusForTxIDMined.String(), Depth: &depth}
}

// depthAt is the confirmation count of a block at height: 1 at the tip.
func (s *AnvilServices) depthAt(height uint32) int {
	depth := int64(s.headerStore.Tip()) - int64(height) + 1
	if depth < 1 {
		depth = 1
	}
	return int(depth)
}

// walletTxID parses a txid as display hex, decoding it once. The proof store
// keys lowercase. The error never repeats the input.
func walletTxID(txid string) (*chainhash.Hash, string, error) {
	key := strings.ToLower(txid)
	raw, err := hex.DecodeString(key)
	if err != nil || len(raw) != chainhash.HashSize {
		return nil, "", errors.New("invalid txid: want 64 hex characters")
	}
	slices.Reverse(raw) // display order to the hash's internal order
	hash, err := chainhash.NewHash(raw)
	if err != nil {
		return nil, "", errors.New("invalid txid: want 64 hex characters")
	}
	return hash, key, nil
}
