package api

import (
	"fmt"

	"github.com/BSVanon/Anvil/internal/publicerr"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

// maxDirectPaymentInputs caps how many inputs verifyDirectPaymentInputs will
// verify on one X-Bsv-Payment transaction. Each input runs the same
// checkNonceUnlockingScript + runNonceScripts pair the removed X402-Proof
// scheme's nonce spend used (payment_bounds.go), bounded at nonceScriptTimeout (2s)
// and a push-only P2PKH shape. A typical x402 micropayment spends one or a
// few inputs; 10 bounds the worst case at 10 * nonceScriptTimeout (20s)
// while leaving headroom for a wallet that coalesces several small UTXOs.
// Without this cap, maxPaymentHeaderBytes (256 KiB) alone would still allow
// several thousand minimal inputs in one transaction.
const maxDirectPaymentInputs = 10

// errDirectPaymentUnverifiable marks a direct-payment transaction that cannot
// reach its input-script checks. It carries the stable code used for malformed
// input envelopes; script shape and execution failures remain uncoded.
var errDirectPaymentUnverifiable = &paymentRefusal{
	code: codeDirectPaymentUnverifiable,
	msg:  "direct payment cannot be verified",
}

var (
	errDirectPaymentScriptShape  = publicerr.New("input script is not a P2PKH spend")
	errDirectPaymentScriptVerify = publicerr.New("input script did not verify")
)

func directPaymentUnverifiable(msg string) error {
	return &paymentRefusal{code: codeDirectPaymentUnverifiable, msg: msg, cause: errDirectPaymentUnverifiable}
}

// verifyDirectPaymentInputs checks that every input of tx is a genuine,
// signature-verified P2PKH spend of the source output the client supplied,
// using go-sdk's own script interpreter, behind payment_bounds.go's
// checkNonceUnlockingScript and runNonceScripts, never a hand-rolled check.
// This machinery predates the removed X402-Proof scheme, which verified its
// nonce input the same way; it is shared, not proof-specific, and this is
// now its only caller.
//
// Each input must carry the output it spends, as every input of an Extended
// Format (BRC-30) transaction does. An input without one is refused as
// unverifiable rather than trusted, so a plain raw transaction is refused.
// Atomic BEEF is not parsed. The check proves that the signatures match the
// outputs the client supplied, not that those outputs exist; ARC's
// acceptance, which verifyDirectPayment requires, shows that.
//
// The locking script must also be exactly P2PKH, as on the nonce path: it
// comes from the payer's own claim, with nothing on-chain to check it
// against here, and an arbitrary, unbounded script run through the
// interpreter on this no-login endpoint would let any caller spend the
// node's CPU and memory. P2PKH's fixed shape leaves no such room.
func verifyDirectPaymentInputs(tx *transaction.Transaction) error {
	if len(tx.Inputs) == 0 {
		return directPaymentUnverifiable("direct payment cannot be verified: no inputs")
	}
	if len(tx.Inputs) > maxDirectPaymentInputs {
		return directPaymentUnverifiable(fmt.Sprintf("direct payment cannot be verified: %d inputs, the most a direct payment verifies is %d",
			len(tx.Inputs), maxDirectPaymentInputs))
	}
	for i, input := range tx.Inputs {
		out := input.SourceTxOutput()
		if out == nil {
			return directPaymentUnverifiable(fmt.Sprintf("direct payment cannot be verified: input %d does not carry the output it spends (send the transaction in Extended Format, BRC-30)", i))
		}
		if out.LockingScript == nil {
			return directPaymentUnverifiable(fmt.Sprintf("direct payment cannot be verified: input %d's source output has no locking script", i))
		}
		if input.UnlockingScript == nil || len(*input.UnlockingScript) == 0 {
			return directPaymentUnverifiable(fmt.Sprintf("direct payment cannot be verified: input %d has no unlocking script", i))
		}
		if err := checkNonceUnlockingScript(out.LockingScript, input.UnlockingScript); err != nil {
			return fmt.Errorf("%w: %v", errDirectPaymentScriptShape, err)
		}
		if err := runNonceScripts(tx, i, out); err != nil {
			return fmt.Errorf("%w: %v", errDirectPaymentScriptVerify, err)
		}
	}
	return nil
}
