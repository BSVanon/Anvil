package api

import (
	"net/http"

	"github.com/BSVanon/Anvil/internal/envelope"
)

// TopicMonetizationResolver looks up a topic's payment or token rule from the
// envelope store's rule pin. This is how the payment gate becomes topic-aware
// without coupling to the full envelope store.
type TopicMonetizationResolver struct {
	store *envelope.Store
}

type publicEnvelopeVisibility interface {
	PublicEnvelopeAllowed(*envelope.Envelope, ...envelope.Origin) bool
}

// NewTopicMonetizationResolver creates a resolver backed by the envelope store.
func NewTopicMonetizationResolver(store *envelope.Store) *TopicMonetizationResolver {
	return newTopicMonetizationResolver(store, nil)
}

// newTopicMonetizationResolver takes a visibility policy only so its callers
// keep one shape; the rule is read from the pin, which a public envelope alone
// can form, so there is nothing left to filter.
func newTopicMonetizationResolver(store *envelope.Store, _ publicEnvelopeVisibility) *TopicMonetizationResolver {
	if store == nil {
		return nil
	}
	return &TopicMonetizationResolver{store: store}
}

// Resolve returns the topic's rule, or nil if none. The rule is the record
// the envelope store pins per exact topic (envelope/rulepin.go): the first
// signer to post a rule-bearing PUBLIC envelope on the topic owns it, and only
// that signer's newer envelopes (or the operator, via topic_rule_signers or
// /admin/topic-rules) change it. One key read; no envelope scan, so no flood
// of other keys' envelopes can hide the rule, and a signer's future-dated or
// newer envelope from another key can never replace it.
//
// A pin is only ever formed or updated by a public envelope, so a
// private-only monetized topic still answers exactly like a topic that does
// not exist (no payee, no price, no token requirement to probe for). The pin
// is for the topic's own envelopes only, never a sub-topic's such as
// "topic:x".
//
// The heartbeat topic (mesh:heartbeat) never has a topic-level rule: the
// node's own heartbeats never monetize. An envelope's own monetization still
// redacts its payload (envelope_redaction.go).
func (r *TopicMonetizationResolver) Resolve(topic string) *envelope.Monetization {
	mon, _ := r.ResolveChecked(topic)
	return mon
}

// ResolveChecked is Resolve, but a store read fault is returned instead of
// being read as "no rule". The payment and token gates answer it with a
// retryable 503, never with the node's own price or a free redacted 200.
func (r *TopicMonetizationResolver) ResolveChecked(topic string) (*envelope.Monetization, error) {
	if r == nil || topic == "" || topic == heartbeatTopic {
		return nil, nil
	}
	return r.store.TopicRuleChecked(topic)
}

// writeRuleUnavailable is the retryable answer when a topic's rule cannot be read.
func writeRuleUnavailable(w http.ResponseWriter) {
	w.Header().Set("Retry-After", "1")
	writeCodedError(w, http.StatusServiceUnavailable, "ERR_TOPIC_RULE_UNAVAILABLE", "The topic's payment rule could not be read. Try again.")
}

// resolvePayees determines the payee list for a request based on the
// topic's monetization metadata and the node's config.
//
// Returns the payee list, whether this is a token-gated topic (skip x402),
// and whether the node payee is a fallback for a disabled app model.
// An empty payee list with tokenGated=false means the request is free (pass through).
func (pg *PaymentGate) resolvePayees(r *http.Request) (payees []Payee, tokenGated, disabledFallback bool, err error) {
	// The node's payee, only when the node charges on this path; the same
	// price and script the gate records for the per-envelope decision
	// (nodePayee, node_price_context.go).
	nodePayee := pg.nodePayee(r)

	// Check if this request targets a topic with monetization metadata.
	// Topic-level monetization (passthrough/split pricing, token gating)
	// only ever applies on a content route (isAppContentRoute,
	// content_route.go), the routes that actually serve that topic's
	// content. On every other route, and on every write, only the node's
	// own per-path price (nodePayee) ever applies, and tokenGated is always
	// false, so no topic's declared pricing or token model can replace or
	// waive the node's toll there. Resolve reads the topic's own envelopes
	// only, so a sub-topic's monetization never applies either.
	topic := r.URL.Query().Get("topic")
	if pg.resolver == nil || topic == "" || !isAppContentRoute(r) {
		if nodePayee != nil {
			return []Payee{*nodePayee}, false, false, nil
		}
		return nil, false, false, nil // node is free, no app monetization to check
	}

	mon, err := pg.resolver.ResolveChecked(topic)
	if err != nil {
		return nil, false, false, err
	}
	if mon == nil {
		if nodePayee != nil {
			return []Payee{*nodePayee}, false, false, nil
		}
		return nil, false, false, nil
	}

	switch mon.Model {
	case envelope.MonetizationPassthrough:
		if !pg.allowPassthrough {
			if nodePayee != nil {
				return []Payee{*nodePayee}, false, true, nil
			}
			return nil, false, true, nil
		}
		return []Payee{{
			Role:             "content",
			LockingScriptHex: mon.PayeeLockingScriptHex,
			AmountSats:       capAppPrice(mon.PriceSats, pg.maxAppPriceSats),
		}}, false, false, nil

	case envelope.MonetizationSplit:
		if !pg.allowSplit {
			if nodePayee != nil {
				return []Payee{*nodePayee}, false, true, nil
			}
			return nil, false, true, nil
		}
		appPayee := Payee{
			Role:             "content",
			LockingScriptHex: mon.PayeeLockingScriptHex,
			AmountSats:       capAppPrice(mon.PriceSats, pg.maxAppPriceSats),
		}
		if nodePayee != nil {
			return []Payee{*nodePayee, appPayee}, false, false, nil
		}
		return []Payee{appPayee}, false, false, nil

	case envelope.MonetizationToken:
		// tokenGated=true tells the caller (payment.go's Middleware) to
		// check the request's appTokenTopic context value before admitting
		// for free — this function has no access to that per-request
		// state, and never grants the free pass itself. Without a
		// validated token, a token-model topic owes the node's own price
		// like any other topic.
		if nodePayee != nil {
			return []Payee{*nodePayee}, true, false, nil
		}
		return nil, true, false, nil

	case envelope.MonetizationFree:
		if nodePayee != nil {
			return []Payee{*nodePayee}, false, false, nil
		}
		return nil, false, false, nil

	default:
		if nodePayee != nil {
			return []Payee{*nodePayee}, false, false, nil
		}
		return nil, false, false, nil
	}
}

// capAppPrice is what this node charges for an app's declared price: at most
// maxAppPriceSats (max_app_price_sats) when that is above 0. The 402
// challenge asks for this price, and a payment unredacts an envelope only
// when it pays at least this price (paymentCovers, paid_outputs_context.go).
func capAppPrice(price, maxAppPriceSats int) int {
	if maxAppPriceSats > 0 && price > maxAppPriceSats {
		return maxAppPriceSats
	}
	return price
}
