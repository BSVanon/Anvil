package api

import (
	"net/http"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/envelope"
)

// The operator's view of who may set a /data topic's payment or token rule
// (envelope/rulepin.go): list the pins, name a signer for a topic, clear a
// pin. The routes sit behind the admin mux's operator guard. A listing carries
// the topic, the signer's public key, where the pin came from, the rule's
// model and price; never a payee script, a token key or any private key.

type adminTopicRule struct {
	Topic  string `json:"topic"`
	Signer string `json:"signer"`
	Source string `json:"source"`
	// ExpiresAtMs is when a claim held only by ephemeral envelopes lapses
	// (unix ms); absent means the pin is permanent.
	ExpiresAtMs int64  `json:"expires_at_ms,omitempty"`
	Model       string `json:"model,omitempty"`
	PriceSats   int    `json:"price_sats,omitempty"`
	// Declared is true when api.app_payments.topic_rule_signers names this
	// topic: a clear lasts only until the next start, which applies it again.
	Declared bool `json:"declared"`
}

type adminTopicRulesList struct {
	Rules []adminTopicRule `json:"rules"`
	Total int              `json:"total"`
}

type adminTopicRuleChange struct {
	Topic  string `json:"topic"`
	Signer string `json:"signer"`
}

func (s *Server) adminTopicRuleView(pin envelope.RulePin) adminTopicRule {
	view := adminTopicRule{Topic: pin.Topic, Signer: pin.Signer, Source: pin.Source, ExpiresAtMs: pin.ExpiresAtMs}
	if pin.Monetization != nil {
		view.Model, view.PriceSats = pin.Monetization.Model, pin.Monetization.PriceSats
	}
	_, view.Declared = s.admin.cfg.TopicRuleDeclared[pin.Topic]
	return view
}

func (s *Server) handleAdminTopicRules(w http.ResponseWriter, _ *http.Request) {
	if s.envelopeStore == nil {
		writeError(w, http.StatusServiceUnavailable, "topic rules unavailable")
		return
	}
	pins, total, err := s.envelopeStore.ListTopicRules()
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "topic rules unavailable")
		return
	}
	list := adminTopicRulesList{Rules: make([]adminTopicRule, 0, len(pins)), Total: total}
	for _, pin := range pins {
		list.Rules = append(list.Rules, s.adminTopicRuleView(pin))
	}
	writeJSON(w, http.StatusOK, list)
}

func (s *Server) handleAdminTopicRulesSet(w http.ResponseWriter, r *http.Request) {
	if s.envelopeStore == nil {
		writeError(w, http.StatusServiceUnavailable, "topic rules unavailable")
		return
	}
	var change adminTopicRuleChange
	if err := decodeAdminJSON(w, r, &change); err != nil {
		writeAdminDecodeError(w, err, "invalid topic rule")
		return
	}
	topic, signer, err := config.ParseTopicRuleSigner(change.Topic + "=" + change.Signer)
	if err != nil || topic != change.Topic {
		writeError(w, http.StatusBadRequest, "invalid topic rule")
		return
	}
	if !s.lockAdminMutation(w, r) {
		return
	}
	pin, err := s.envelopeStore.SetTopicRuleSigner(topic, signer)
	s.admin.adminMu.Unlock()
	if err != nil || pin == nil {
		writeError(w, http.StatusServiceUnavailable, "topic rules unavailable")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"rule": s.adminTopicRuleView(*pin)})
}

func (s *Server) handleAdminTopicRulesClear(w http.ResponseWriter, r *http.Request) {
	if s.envelopeStore == nil {
		writeError(w, http.StatusServiceUnavailable, "topic rules unavailable")
		return
	}
	if err := drainAdminBody(w, r); err != nil {
		writeError(w, http.StatusBadRequest, "invalid topic rule")
		return
	}
	topic := r.URL.Query().Get("topic")
	if topic == "" {
		writeError(w, http.StatusBadRequest, "topic is required")
		return
	}
	if !s.lockAdminMutation(w, r) {
		return
	}
	cleared, err := s.envelopeStore.ClearTopicRule(topic)
	s.admin.adminMu.Unlock()
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "topic rules unavailable")
		return
	}
	_, declared := s.admin.cfg.TopicRuleDeclared[topic]
	writeJSON(w, http.StatusOK, map[string]any{"cleared": cleared, "declared": declared})
}
