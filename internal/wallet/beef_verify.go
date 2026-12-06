package wallet

import (
	"context"

	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/transaction/chaintracker"
)

// VerifyAtomicBEEF runs on atomic the SPV check the toolbox runs inside
// InternalizeAction before it stores anything (go-wallet-toolbox v0.192.2
// pkg/storage/internal/actions/internalize_verify.go: NewBeefFromAtomicBytes,
// then DefaultBeefVerifier.VerifyBeef, which is go-sdk
// transaction.(*Beef).Verify(ctx, chainTracker, false)), with the node's
// header store as the chain tracker (AnvilServices.IsValidRootForHeight), the
// same tracker the toolbox storage was given.
//
// false, nil: these bytes do not verify (malformed, structurally incomplete, or
// a merkle root the header store does not hold at that height), a verdict that
// cannot change for the same bytes while the headers stand. An error means the
// header store could not answer, so nothing is known.
func (w *broadcastAwareWallet) VerifyAtomicBEEF(ctx context.Context, atomic []byte) (bool, error) {
	return verifyAtomicBEEF(ctx, w.chain, atomic)
}

func verifyAtomicBEEF(ctx context.Context, chain chaintracker.ChainTracker, atomic []byte) (bool, error) {
	beef, _, err := transaction.NewBeefFromAtomicBytes(atomic)
	if err != nil {
		return false, nil
	}
	return beef.Verify(ctx, chain, false)
}
