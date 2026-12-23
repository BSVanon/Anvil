package config

import (
	"encoding/hex"
	"fmt"
	"strings"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
)

// ParseTopicRuleSigner splits one "<topic>=<compressed pubkey hex>" entry. The
// topic is any non-empty string, the rule Envelope.Validate applies, so every
// topic a pin can carry can be set and cleared; the signer must be a
// compressed secp256k1 key that lies on the curve, and is returned lowercased.
func ParseTopicRuleSigner(entry string) (topic, signer string, err error) {
	cut := strings.LastIndexByte(entry, '=')
	if cut <= 0 {
		return "", "", fmt.Errorf("%q is not <topic>=<compressed public key hex>", entry)
	}
	topic, signer = entry[:cut], strings.ToLower(entry[cut+1:])
	if !isCompressedPubKeyHex(signer) || !isOnCurveKey(signer) {
		return "", "", fmt.Errorf("signer in %q is not a valid compressed public key in hex", topic)
	}
	return topic, signer, nil
}

// isOnCurveKey reports whether the hex compressed key parses as a point on the
// curve. It is separate from isCompressedPubKeyHex, which other settings use
// for shape only, so their behaviour is unchanged.
func isOnCurveKey(value string) bool {
	raw, err := hex.DecodeString(value)
	if err != nil {
		return false
	}
	_, err = ec.PublicKeyFromBytes(raw)
	return err == nil
}

// TopicRuleSignerMap returns the declared topic -> signer pairs, already
// validated by finalizeTopicRules.
func (c AppPaymentConfig) TopicRuleSignerMap() map[string]string {
	out := make(map[string]string, len(c.TopicRuleSigners))
	for _, entry := range c.TopicRuleSigners {
		if topic, signer, err := ParseTopicRuleSigner(entry); err == nil {
			out[topic] = signer
		}
	}
	return out
}

// finalizeTopicRules validates envelopes.max_future_skew_secs,
// envelopes.max_topic_bytes and
// api.app_payments.topic_rule_signers, normalizing the signers to lowercase.
func finalizeTopicRules(cfg *Config) error {
	if err := validateInt("envelopes.max_future_skew_secs", cfg.Envelopes.MaxFutureSkewSecs, 60, 86400); err != nil {
		return err
	}
	if err := validateInt("envelopes.max_topic_bytes", cfg.Envelopes.MaxTopicBytes, 16, 4096); err != nil {
		return err
	}
	seen := make(map[string]bool, len(cfg.API.AppPayments.TopicRuleSigners))
	normalized := make([]string, 0, len(cfg.API.AppPayments.TopicRuleSigners))
	for _, entry := range cfg.API.AppPayments.TopicRuleSigners {
		topic, signer, err := ParseTopicRuleSigner(entry)
		if err != nil {
			return fmt.Errorf("api.app_payments.topic_rule_signers: %w", err)
		}
		if seen[topic] {
			return fmt.Errorf("api.app_payments.topic_rule_signers: topic %q is listed twice", topic)
		}
		seen[topic] = true
		normalized = append(normalized, topic+"="+signer)
	}
	cfg.API.AppPayments.TopicRuleSigners = normalized
	return nil
}
