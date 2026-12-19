package api

import (
	"context"
	"encoding/hex"
	"net/http"

	"github.com/bsv-blockchain/go-sdk/transaction"
)

// verifiedPayment is what a verified x402 payment paid: for each locking
// script, the largest single output paying it, and the app-price cap of the
// gate that verified it. The payment gate's Middleware (payment.go) sets it as
// a request-context value, through withPayment, once a proof or direct payment
// has verified; a client can neither set nor read it.
//
// It carries the payment's outputs and never a topic, so each envelope's
// redaction (envelopeForRequest, envelope_redaction.go) asks whether this
// payment paid that envelope's own payee its own price. Like withPaid's
// marker (paid_context.go), it marks a request paid, never authenticated: it
// never unlocks a `private` envelope.
type verifiedPayment struct {
	outputs         map[string]uint64 // locking script bytes -> the largest single output paying it
	indexed         []verifiedOutput  // every output, retaining its transaction index
	maxAppPriceSats int               // the gate's max_app_price_sats, 0 when none
	nodeCoverage    uint64            // what a BRC-121 payment paid the node: node coverage only (brc121.go)
	nodeOutput      *int              // BRC-121's verified x-bsv-vout
	txid            string            // the verified payment's transaction ID
	paidSats        int               // verified receipt amount across its payees
}

type verifiedPaymentKey struct{}

type verifiedOutput struct {
	index    int
	script   []byte
	satoshis uint64
}

// paidOutputs maps each locking script tx's outputs pay to the largest single
// output paying it.
func paidOutputs(tx *transaction.Transaction) map[string]uint64 {
	outs := make(map[string]uint64, len(tx.Outputs))
	for _, out := range tx.Outputs {
		if out.LockingScript == nil {
			continue
		}
		key := string(*out.LockingScript)
		if out.Satoshis > outs[key] {
			outs[key] = out.Satoshis
		}
	}
	return outs
}

func indexedPaidOutputs(tx *transaction.Transaction) []verifiedOutput {
	outs := make([]verifiedOutput, 0, len(tx.Outputs))
	for index, out := range tx.Outputs {
		if out.LockingScript == nil {
			continue
		}
		outs = append(outs, verifiedOutput{index: index, script: []byte(*out.LockingScript), satoshis: out.Satoshis})
	}
	return outs
}

// paidTotals maps each locking script tx's outputs pay to the sum of the
// outputs paying it: what the payment paid that script in all.
func paidTotals(tx *transaction.Transaction) map[string]uint64 {
	sums := make(map[string]uint64, len(tx.Outputs))
	for _, out := range tx.Outputs {
		if out.LockingScript != nil {
			sums[string(*out.LockingScript)] += out.Satoshis
		}
	}
	return sums
}

// withPayment returns ctx marked paid (withPaid) and carrying what receipt's
// verified payment paid, with this gate's app-price cap. When that payment
// pays the node's own positive price recorded for the request (nodePrice), it
// also carries the gate's node-fee mark (nodeFeeVerified).
func (pg *PaymentGate) withPayment(ctx context.Context, receipt *X402Receipt) context.Context {
	payment := &verifiedPayment{
		outputs:         receipt.outputs,
		indexed:         receipt.indexed,
		maxAppPriceSats: pg.maxAppPriceSats,
		nodeCoverage:    receipt.nodeCoverage,
		nodeOutput:      receipt.nodeOutput,
		txid:            receipt.TxID,
		paidSats:        receipt.Satoshis,
	}
	ctx = context.WithValue(withPaid(ctx), verifiedPaymentKey{}, payment)
	np, _ := ctx.Value(nodePriceKey{}).(*nodePrice)
	if paid, output := payment.paysNodePrice(np); paid {
		ctx = context.WithValue(ctx, nodeFeeVerifiedKey{}, &nodeFeeVerified{output: output})
	}
	return ctx
}

// paymentCovers reports whether r carries a verified payment with one output
// that pays payeeScriptHex at least priceSats, capped as the verifying gate
// caps app prices (capAppPrice, payment_resolve.go): the price its 402
// challenge asks for that payee.
func paymentCovers(r *http.Request, payeeScriptHex string, priceSats int) bool {
	p, ok := r.Context().Value(verifiedPaymentKey{}).(*verifiedPayment)
	if !ok || payeeScriptHex == "" {
		return false
	}
	script, err := hex.DecodeString(payeeScriptHex)
	if err != nil {
		return false
	}
	paid, ok := p.outputs[string(script)]
	price := capAppPrice(priceSats, p.maxAppPriceSats)
	return ok && price > 0 && paid >= uint64(price)
}
