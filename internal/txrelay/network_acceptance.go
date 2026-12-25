package txrelay

import (
	"context"
	"errors"
	"time"

	declaredadmission "github.com/BSVanon/Anvil/internal/overlay/declared/admission"
	"github.com/BSVanon/Anvil/internal/overlay/provenance"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/transaction/chaintracker"
)

const networkAcceptanceTimeout = 15 * time.Second

// NetworkAdmissionCheck returns the declared-topic network policy hook. GASP
// contexts probe only; public submits walk broadcasters synchronously.
func (b *Broadcaster) NetworkAdmissionCheck(tracker chaintracker.ChainTracker) declaredadmission.NetworkCheck {
	return func(ctx context.Context, beef *transaction.Beef, txid *chainhash.Hash) error {
		return b.checkNetworkAcceptance(ctx, beef, txid, tracker, provenance.IsGASPSync(ctx))
	}
}

func (b *Broadcaster) checkNetworkAcceptance(ctx context.Context, beef *transaction.Beef, txid *chainhash.Hash, tracker chaintracker.ChainTracker, probeOnly bool) error {
	ctx, cancel := boundNetworkAcceptance(ctx)
	defer cancel()
	if subjectProofValid(ctx, beef, txid, tracker) {
		return nil
	}
	if b == nil || b.arc == nil || txid == nil {
		return declaredadmission.ErrNetworkUnconfirmed
	}
	if probeOnly {
		return classifyHistoricalStatus(b.arc.probeAnyStatusContext(ctx, txid.String()))
	}
	return b.arc.submitForNetworkAcceptance(ctx, beef, txid)
}

func boundNetworkAcceptance(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) <= networkAcceptanceTimeout {
		return context.WithCancel(ctx)
	}
	return context.WithTimeout(ctx, networkAcceptanceTimeout)
}

func subjectProofValid(ctx context.Context, beef *transaction.Beef, txid *chainhash.Hash, tracker chaintracker.ChainTracker) bool {
	if beef == nil || txid == nil || tracker == nil {
		return false
	}
	clone := beef.Clone()
	tx := clone.FindAtomicTransactionByHash(txid)
	if tx == nil || tx.MerklePath == nil {
		return false
	}
	root, err := tx.MerklePath.ComputeRoot(txid)
	if err != nil {
		return false
	}
	valid, err := tracker.IsValidRootForHeight(ctx, root, tx.MerklePath.BlockHeight)
	return err == nil && valid
}

func networkAccepted(response *ARCResponse, txid string) bool {
	if response == nil || response.TxID != txid {
		return false
	}
	return response.Status == "SEEN_ON_NETWORK" || arcStatusClaimsBlock(response.Status)
}

// arcStatusClaimsBlock is the one list of ARC statuses that claim a block,
// matched exactly.
func arcStatusClaimsBlock(status string) bool {
	switch status {
	case "MINED", "IMMUTABLE", "CONFIRMED":
		return true
	default:
		return false
	}
}

func classifyHistoricalStatus(response *ARCResponse) error {
	if response == nil {
		return declaredadmission.ErrNetworkUnconfirmed
	}
	if networkAccepted(response, response.TxID) {
		return nil
	}
	switch response.Status {
	case "REJECTED":
		return declaredadmission.ErrNetworkRejected
	case "DOUBLE_SPEND_ATTEMPTED":
		return declaredadmission.ErrNetworkDoubleSpend
	default:
		return declaredadmission.ErrNetworkStatusUnaccepted
	}
}

func (c *ARCClient) probeAnyStatusContext(ctx context.Context, txid string) *ARCResponse {
	if c == nil {
		return nil
	}
	for _, index := range c.probeIndices() {
		if ctx.Err() != nil {
			return nil
		}
		endpoint := c.endpoints[index]
		result := c.queryEndpoint(ctx, endpoint, txid)
		if result.cooldownReason != "" {
			c.startCooldown(index, endpoint, result.cooldownReason)
		}
		if response := result.response; response != nil && response.TxID == txid && response.Status != "" {
			return cloneARCResponse(response)
		}
	}
	return nil
}

func (c *ARCClient) submitForNetworkAcceptance(ctx context.Context, beef *transaction.Beef, txid *chainhash.Hash) error {
	if beef == nil || txid == nil {
		return declaredadmission.ErrNetworkUnconfirmed
	}
	clone := beef.Clone()
	tx := clone.FindAtomicTransactionByHash(txid)
	if tx == nil {
		return declaredadmission.ErrNetworkUnconfirmed
	}
	ef, err := tx.EF()
	if err != nil {
		return declaredadmission.ErrNetworkUnconfirmed
	}
	txidText := txid.String()
	input := submitInput{wire: ef, standard: tx.Bytes(), txid: txidText}
	indices := c.walkIndices(false)
	if len(indices) == 0 {
		return declaredadmission.ErrNetworkUnconfirmed
	}

	var fallback []byte
	for position, index := range indices {
		if ctx.Err() != nil {
			return declaredadmission.ErrNetworkUnconfirmed
		}
		endpoint := c.endpoints[index]
		attemptCtx, attemptCancel := c.attemptContext(ctx, indices, position)
		result := c.submitEndpoint(attemptCtx, endpoint, input)
		if needsOrphanFallback(result) {
			if fallback == nil {
				fallback, err = focalAncestorBEEF(clone, txid)
			}
			if err == nil {
				result = c.submitEndpoint(attemptCtx, endpoint, submitInput{
					wire: fallback, standard: input.standard, txid: txidText,
				})
			}
		}
		attemptCancel()
		if result.cooldownReason != "" {
			c.startCooldown(index, endpoint, result.cooldownReason)
		}
		if verdict, final := c.classifySubmitResult(ctx, txidText, result); final {
			return verdict
		}
	}
	return declaredadmission.ErrNetworkUnconfirmed
}

func needsOrphanFallback(result attemptResult) bool {
	return result.response != nil && result.response.Status == "SEEN_IN_ORPHAN_MEMPOOL" ||
		IsMissingInputsSubmit(result.err)
}

func focalAncestorBEEF(beef *transaction.Beef, txid *chainhash.Hash) ([]byte, error) {
	tx := beef.FindAtomicTransactionByHash(txid)
	ancestry, err := transaction.NewBeefFromTransaction(tx)
	if err != nil {
		return nil, err
	}
	ancestry.Version = transaction.BEEF_V2
	ancestry.NewestTxID = txid
	return ancestry.Bytes()
}

func (c *ARCClient) classifySubmitResult(ctx context.Context, txid string, result attemptResult) (error, bool) {
	response := result.response
	if networkAccepted(response, txid) {
		return nil, true
	}
	if IsDuplicateSubmit(response, result.err) {
		return classifyProbedStatus(c.probeAnyStatusContext(ctx, txid), false), true
	}
	if response != nil && response.TxID == txid {
		switch response.Status {
		case "REJECTED":
			return declaredadmission.ErrNetworkRejected, true
		case "DOUBLE_SPEND_ATTEMPTED":
			return classifyProbedStatus(c.probeAnyStatusContext(ctx, txid), true), true
		}
	}
	var httpErr *ARCHTTPError
	if errors.As(result.err, &httpErr) && httpErr.Refused() && !IsMissingInputsSubmit(result.err) {
		return declaredadmission.ErrNetworkRejected, true
	}
	return nil, false
}

func classifyProbedStatus(response *ARCResponse, doubleSpendFallback bool) error {
	if response != nil {
		if networkAccepted(response, response.TxID) {
			return nil
		}
		if response.Status == "REJECTED" {
			return declaredadmission.ErrNetworkRejected
		}
	}
	if doubleSpendFallback {
		return declaredadmission.ErrNetworkDoubleSpend
	}
	return declaredadmission.ErrNetworkUnconfirmed
}
