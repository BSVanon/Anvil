package api

import (
	"context"
	"encoding/hex"
	"net/http"

	"github.com/BSVanon/Anvil/internal/envelope"
)

// nodePrice is the node's own price for a request's route and the script it
// is paid to, exactly as the payment gate that priced the request applied
// them (PaymentGate.nodePayee). The gate's Middleware records it in the
// request's context before anything else, so it is there however the gate
// lets the request through: paid, admitted free for a validated app token, or
// free because the price is 0. Like the other payment and token markers, it is
// a context value a client can neither set nor read.
//
// The node's price is decided for each envelope, the same as an app's
// (envelopeCovered, envelope_redaction.go). The 402 challenge prices a request
// from the newest public envelope on its topic (resolvePayees), and that
// envelope's rule can waive the node's price for the request: a token-model
// rule admits a validated token free, and a passthrough rule names only its
// app's payee. Neither waives it for the topic's other envelopes. A
// node-priced envelope (nodePriced) is unlocked only by a verified payment
// with one output that pays script at least sats, whatever rule the newest
// envelope on its topic declares. For an SSE subscription, the subscribe
// request's record holds for the life of the stream.
type nodePrice struct {
	sats   int    // 0 when the node charges nothing on the route
	script []byte // nil when the node's payee script is not valid hex, which nothing can pay
}

type nodePriceKey struct{}

// nodePayee is the node's own payee for r, or nil when the node charges
// nothing there: its price for r (requestPrice: the handler's price for r,
// else its route's), paid to its payee script, when the price is above 0 and
// the script is set.
func (pg *PaymentGate) nodePayee(r *http.Request) *Payee {
	price := pg.requestPrice(r)
	if price <= 0 || pg.payeeScriptHex == "" {
		return nil
	}
	return &Payee{Role: "infrastructure", LockingScriptHex: pg.payeeScriptHex, AmountSats: price}
}

// withNodePrice returns r carrying the node's own price for r's route
// (nodePrice). A payee script that is not valid hex is recorded as no script,
// so nothing covers the price rather than a prefix of it.
func (pg *PaymentGate) withNodePrice(r *http.Request) *http.Request {
	np := &nodePrice{}
	if p := pg.nodePayee(r); p != nil {
		np.sats = p.AmountSats
		if script, err := hex.DecodeString(p.LockingScriptHex); err == nil {
			np.script = script
		}
	}
	return r.WithContext(context.WithValue(r.Context(), nodePriceKey{}, np))
}

// nodePriced reports whether env's payload pays the node's own price on a
// route where the node charges: every envelope except a passthrough one,
// whose price the operator lets its app take in place of the node's
// (allow_passthrough), and a token-model one, whose app sells its own
// credentials. An unmonetized envelope, a free-model one and a split one are
// node-priced; so is any other model, which Monetization.Validate never lets
// in, rather than letting it skip the node's price.
func nodePriced(env *envelope.Envelope) bool {
	mon := env.Monetization
	return mon == nil || (mon.Model != envelope.MonetizationPassthrough && mon.Model != envelope.MonetizationToken)
}

// nodePriceCovered reports whether r has paid the node's own price recorded
// by the gate that priced it (nodePrice): true when that price is 0 or no
// gate ran, since a free node prices nothing; otherwise only when r carries a
// verified payment with one output that pays the node's own payee script at
// least that price, on the X-Bsv-Payment path, or a BRC-121 payment of at
// least that price to the node wallet (its nodeCoverage). An output paying
// any other script, an app's or the payer's own, never counts.
func nodePriceCovered(r *http.Request) bool {
	np, _ := r.Context().Value(nodePriceKey{}).(*nodePrice)
	if np == nil || np.sats <= 0 {
		return true
	}
	p, _ := r.Context().Value(verifiedPaymentKey{}).(*verifiedPayment)
	paid, _ := p.paysNodePrice(np)
	return paid
}

// paysNodePrice reports whether p pays np's positive price, by the rules of
// nodePriceCovered, and the transaction output it claims for it (-1 when no
// single output is known). The index lets another obligation exclude that
// same output. A nil payment, a missing price or a price of 0 pays nothing.
func (p *verifiedPayment) paysNodePrice(np *nodePrice) (bool, int) {
	if p == nil || np == nil || np.sats <= 0 {
		return false, -1
	}
	if p.nodeCoverage >= uint64(np.sats) {
		if p.nodeOutput != nil {
			return true, *p.nodeOutput
		}
		return true, -1
	}
	if len(np.script) == 0 {
		return false, -1
	}
	for _, out := range p.indexed {
		if out.satoshis >= uint64(np.sats) && string(out.script) == string(np.script) {
			return true, out.index
		}
	}
	paid, ok := p.outputs[string(np.script)]
	return ok && paid >= uint64(np.sats), -1
}

// nodeFeeVerified is the payment gate's explicit mark that a verified payment
// paid the node's own positive price for the request's route, with the output
// claimed for it (paysNodePrice). Only withPayment sets it, as the gate hands
// a verified payment on; a request the gate lets through without one (a price
// of 0, no node payee, a validated app token) never carries it, and nothing
// treats its absence as covered. A paid queue send is admitted only with it.
// Like the other payment markers, a client can neither set nor read it.
type nodeFeeVerified struct{ output int }

type nodeFeeVerifiedKey struct{}

// verifiedNodeFee returns the output the payment gate claimed for the node
// fee, and false when the gate did not mark the fee verified.
func verifiedNodeFee(r *http.Request) (int, bool) {
	mark, _ := r.Context().Value(nodeFeeVerifiedKey{}).(*nodeFeeVerified)
	if mark == nil {
		return -1, false
	}
	return mark.output, true
}
