package nodepost

import (
	"context"
	"errors"
	"slices"

	"github.com/bsv-blockchain/go-sdk/transaction"
)

type proof struct {
	tx *transaction.Transaction
}

func (p *Poster) fetchProof(ctx context.Context, id string) proof {
	raw, _, err := p.deps.Proofs.FetchBEEFQuiet(ctx, id)
	if err != nil || len(raw) == 0 || len(raw) > ByteCap {
		return proof{}
	}
	tx, err := transaction.NewTransactionFromBEEF(raw)
	if err != nil || tx.TxID().String() != id || tx.MerklePath == nil {
		return proof{}
	}
	return proof{tx: tx}
}

func (p *Poster) depth(ctx context.Context, evidence proof) uint32 {
	if evidence.tx == nil || ctx.Err() != nil {
		return 0
	}
	path := evidence.tx.MerklePath
	height, err := p.deps.Headers.CurrentHeight(ctx)
	if err != nil || path.BlockHeight == 0 || path.BlockHeight > height {
		return 0
	}
	valid, err := path.Verify(ctx, evidence.tx.TxID(), p.deps.Headers)
	if err != nil || !valid {
		return 0
	}
	return height - path.BlockHeight + 1
}

func (p *Poster) processRecord(ctx context.Context, height uint32, item record) (outcome string, failed bool) {
	candidates := []Candidate{item.Original}
	minimum := uint32(1)
	if item.Replacement != nil {
		candidates = append(candidates, *item.Replacement)
		minimum = settlementDepth
	}
	seenMined := false
	for i, c := range candidates {
		evidence := p.fetchProof(ctx, c.TxID)
		depth := p.depth(ctx, evidence)
		if depth == 0 {
			p.post(ctx, height, c)
			continue
		}
		seenMined = true
		if depth < minimum {
			p.shallow[item.Key] = evidence
			continue
		}
		if err := p.merge(ctx, c, evidence, minimum); err != nil {
			return "", !errors.Is(err, ErrProofMoved)
		}
		if len(candidates) == 2 {
			if err := p.retireConflict(ctx, candidates[1-i], evidence); err != nil {
				return "", !errors.Is(err, ErrProofMoved)
			}
		}
		return c.TxID, false
	}
	if seenMined || p.deps.Spends == nil {
		return "", false
	}
	evidence := p.competitor(ctx, candidates)
	if evidence.tx == nil {
		return "", false
	}
	for _, c := range candidates {
		if err := p.retireConflict(ctx, c, evidence); err != nil {
			return "", !errors.Is(err, ErrProofMoved)
		}
	}
	return evidence.tx.TxID().String(), false
}

func (p *Poster) post(ctx context.Context, height uint32, c Candidate) {
	if p.lastPost[c.TxID] == height {
		return
	}
	p.lastPost[c.TxID] = height
	// The walk handles exact-txid acceptance and already-known responses.
	// Neither response settles the wallet or changes the journal.
	_, _ = p.deps.Broadcaster.BroadcastBEEFThroughWalk(ctx, c.Signed)
}

func (p *Poster) merge(ctx context.Context, c Candidate, evidence proof, minimum uint32) error {
	tx, err := atomicSubject(c.Signed)
	if err != nil {
		return err
	}
	tx.MerklePath = evidence.tx.MerklePath
	atomic, err := tx.AtomicBEEF(false)
	if err != nil {
		return ErrInput
	}
	return p.deps.Wallet.MergeMined(ctx, c, atomic, p.proofPin(evidence, minimum))
}

func (p *Poster) competitor(ctx context.Context, candidates []Candidate) proof {
	for _, coin := range candidates[0].Funding {
		spent, id, err := p.deps.Spends.Check(ctx, coin)
		if err != nil || !spent || id == "" || slices.ContainsFunc(candidates, func(c Candidate) bool { return c.TxID == id }) {
			continue
		}
		evidence := p.fetchProof(ctx, id)
		if p.depth(ctx, evidence) < settlementDepth {
			continue
		}
		for _, input := range evidence.tx.Inputs {
			if input.SourceTXID != nil && (transaction.Outpoint{Txid: *input.SourceTXID, Index: input.SourceTxOutIndex}).String() == coin {
				return evidence
			}
		}
	}
	return proof{}
}

func (p *Poster) retireConflict(ctx context.Context, c Candidate, evidence proof) error {
	return p.deps.Wallet.RetireConflict(ctx, c, evidence.tx.TxID().String(), p.proofPin(evidence, settlementDepth))
}

func (p *Poster) proofPin(evidence proof, minimum uint32) ProofPin {
	path := evidence.tx.MerklePath
	root, err := path.ComputeRoot(evidence.tx.TxID())
	return func(ctx context.Context) func() {
		if err != nil {
			return nil
		}
		return p.deps.Headers.PinRootAtDepth(ctx, root, path.BlockHeight, minimum)
	}
}
