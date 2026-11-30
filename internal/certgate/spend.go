package certgate

import (
	"github.com/BSVanon/Anvil/internal/spendwatch"
	"github.com/bsv-blockchain/go-sdk/transaction/chaintracker"
)

// TransactionSource fetches transactions by txid for spend verification.
type TransactionSource = spendwatch.TransactionSource

// SpendVerifier fetches a candidate and the referenced output, confirms the
// input relationship, and executes that input against the output script —
// internal/spendwatch.ScriptVerifier's check, shared rather than
// reimplemented here, so certificate revocation and the spend watch's own
// verified Check/poll decision are never two copies of the same logic.
func SpendVerifier(source TransactionSource, chain ...chaintracker.ChainTracker) spendwatch.Verifier {
	return spendwatch.ScriptVerifier(source, chain...)
}
