package api

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"time"

	"github.com/BSVanon/Anvil/internal/refusallog"
	bsvscript "github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/script/interpreter"
	"github.com/bsv-blockchain/go-sdk/script/interpreter/scriptflag"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

// Bounds on the work one payment can make the node do: the size of the
// X-Bsv-Payment header, and the script run verifying its inputs.

// maxPaymentHeaderBytes caps the X-Bsv-Payment value the gate decodes: 256
// KiB (262,144 bytes). BRC-118 measured BEEF payments in a production x402
// wallet (7,416 transactions): 4.9 KB on average and 155.7 KB for a 300-link
// unconfirmed chain, which is about 208 KB as base64 in a BRC-105 JSON
// header, under the cap. The same document puts proxy and CDN header limits
// at 8 to 16 KB and Cloudflare Workers at about 128 KB in total, so a larger
// header rarely arrives through a proxy. Without the cap the HTTP server's
// own 1 MiB header limit applies (net/http DefaultMaxHeaderBytes;
// cmd/anvil/main.go sets no MaxHeaderBytes).
const maxPaymentHeaderBytes = 256 << 10

// maxNonceUnlockingScriptBytes is the size of the largest P2PKH unlocking
// script: a signature push of at most 73 bytes and a public key push of at
// most 65 bytes, each behind a push opcode of at most 5 bytes (OP_PUSHDATA4):
// 5 + 73 + 5 + 65 = 148 bytes.
const maxNonceUnlockingScriptBytes = 148

// maxP2PKHSignatureBytes is a 72-byte DER signature (two 33-byte integers and
// 6 bytes of DER framing) followed by its 1-byte sighash type: 73 bytes.
const maxP2PKHSignatureBytes = 73

// nonceScriptFlags are the flags spv.Verify (go-sdk v1.7.7, spv/verify.go)
// verifies an unmined transaction with, BlockValidationFlags for an unmined
// spend of an unmined output, without its two Chronicle bits. At an unmined
// height every activation has passed on either network, so the zero
// ActivationHeights (every change active) give the same flags as mainnet's
// and testnet's tables (TestNonceScriptFlagsAreNetworkFree). They
// include VerifySigPushOnly, VerifyLowS, VerifyNullFail, VerifyDERSignatures
// and VerifyStrictEncoding. Without Chronicle and UTXOAfterChronicle a direct
// payment's input keeps the epoch it was verified under before
// (WithAfterGenesis: an output created after Genesis, spent under Genesis
// rules), and those rules hold for every transaction version: under
// Chronicle the interpreter waives them, VerifySigPushOnly included, for a
// transaction version above 1.
var nonceScriptFlags = scriptflag.ActivationHeights{}.BlockValidationFlags(math.MaxUint32, math.MaxUint32) &^
	(scriptflag.Chronicle | scriptflag.UTXOAfterChronicle)

// nonceScriptTimeout stops the interpreter on one input. A spend that passes
// checkNonceUnlockingScript runs four opcodes and checks one signature,
// measured at about 0.15 ms per verification over 2,000 runs. The 2 s
// deadline is more than 10,000 times that, so it never cuts off a valid
// spend; it backs the shape check and the flags up. Before these bounds a
// 4 KB unlocking script ran for 7 to 13 s. A variable so tests can shorten
// it.
var nonceScriptTimeout = 2 * time.Second

// errPaymentHeaderTooLarge marks a payment header refused by its size.
var errPaymentHeaderTooLarge = errors.New("payment header too large")

// errNonceUnlockingNotP2PKH marks a direct payment's input refused before the
// interpreter.
var errNonceUnlockingNotP2PKH = errors.New("unlocking script is not a P2PKH spend")

// checkPaymentHeaderSize refuses a payment header value longer than
// maxPaymentHeaderBytes. It reads only the length, so it runs before any
// decode.
func checkPaymentHeaderSize(name, value string) error {
	if len(value) > maxPaymentHeaderBytes {
		return fmt.Errorf("%w: %s is %d bytes, the limit is %d", errPaymentHeaderTooLarge, name, len(value), maxPaymentHeaderBytes)
	}
	return nil
}

// paymentRejectionStatus is the HTTP status for a rejected payment: 431 for a
// header refused by its size, logged via refusallog (rate-limited, with r's
// remote address) so an operator or the canary watching this node can see a
// flood of oversized headers without one log line per request, and 402 for
// everything else, an ordinary payment-protocol outcome rather than the node
// protecting itself, so left unlogged here as before.
func paymentRejectionStatus(r *http.Request, err error) int {
	if errors.Is(err, errPaymentHeaderTooLarge) {
		refusallog.Log(r, http.StatusRequestHeaderFieldsTooLarge, refusallog.ReasonPaymentHeaderTooLarge)
		return http.StatusRequestHeaderFieldsTooLarge
	}
	return http.StatusPaymentRequired
}

// checkNonceUnlockingScript refuses, without running the interpreter, a
// direct payment's input that cannot be a P2PKH spend of the source output
// the client claimed (verifyDirectPaymentInputs, payment_direct_verify.go).
// The only unlocking script that satisfies P2PKH is a signature push
// followed by a public key push. The check does not depend on the
// transaction version, which can waive VerifySigPushOnly under Chronicle
// rules.
func checkNonceUnlockingScript(locking, unlocking *bsvscript.Script) error {
	if !locking.IsP2PKH() {
		return fmt.Errorf("%w: the locking script it spends is not P2PKH", errNonceUnlockingNotP2PKH)
	}
	if len(*unlocking) > maxNonceUnlockingScriptBytes {
		return fmt.Errorf("%w: %d bytes, the most a P2PKH spend needs is %d",
			errNonceUnlockingNotP2PKH, len(*unlocking), maxNonceUnlockingScriptBytes)
	}
	chunks, err := bsvscript.DecodeScript(*unlocking)
	if err != nil {
		return fmt.Errorf("%w: %v", errNonceUnlockingNotP2PKH, err)
	}
	if len(chunks) != 2 || !isDataPush(chunks[0]) || !isDataPush(chunks[1]) {
		return fmt.Errorf("%w: want a signature push and a public key push", errNonceUnlockingNotP2PKH)
	}
	if n := len(chunks[0].Data); n > maxP2PKHSignatureBytes {
		return fmt.Errorf("%w: %d-byte signature, the most is %d", errNonceUnlockingNotP2PKH, n, maxP2PKHSignatureBytes)
	}
	if n := len(chunks[1].Data); n != 33 && n != 65 {
		return fmt.Errorf("%w: %d-byte public key, want 33 or 65", errNonceUnlockingNotP2PKH, n)
	}
	return nil
}

// isDataPush reports whether chunk pushes data with a push opcode
// (OP_DATA_1 to OP_PUSHDATA4). OP_0 and the small-integer opcodes push no
// data a P2PKH spend can use.
func isDataPush(chunk *bsvscript.ScriptChunk) bool {
	return chunk.Op >= bsvscript.OpDATA1 && chunk.Op <= bsvscript.OpPUSHDATA4
}

// runNonceScripts runs the unlocking script of the input at inputIdx against
// sourceOutput under nonceScriptFlags, and stops once nonceScriptTimeout has
// passed.
func runNonceScripts(tx *transaction.Transaction, inputIdx int, sourceOutput *transaction.TransactionOutput) error {
	ctx, cancel := context.WithTimeout(context.Background(), nonceScriptTimeout)
	defer cancel()
	return interpreter.NewEngine().Execute(
		interpreter.WithTx(tx, inputIdx, sourceOutput),
		interpreter.WithFlags(nonceScriptFlags),
		interpreter.WithContext(ctx),
	)
}
