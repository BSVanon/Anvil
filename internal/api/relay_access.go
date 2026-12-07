package api

import (
	"net/http"
	"strings"
	"sync/atomic"

	"github.com/BSVanon/Anvil/internal/config"
)

// relay.allow decides who may use POST /relay/q before the relay spends
// anything. The operator is the identity the node already recognizes on its
// BRC-31 operator routes (api.operator_keys, adminState.hasKey).

// relayAccess is the installed policy. With nothing installed the safe
// default applies: the operator only.
type relayAccess struct {
	mode   string
	listed map[string]struct{}
}

// relayAccessSlot holds what SetRelayAccess installs.
type relayAccessSlot struct{ p atomic.Pointer[relayAccess] }

// SetRelayAccess installs relay.allow and relay.allowed_identities. An empty
// or unknown mode means "operator".
func (s *Server) SetRelayAccess(mode string, identities []string) {
	policy := &relayAccess{mode: strings.ToLower(strings.TrimSpace(mode)), listed: make(map[string]struct{}, len(identities))}
	for _, id := range identities {
		policy.listed[strings.ToLower(strings.TrimSpace(id))] = struct{}{}
	}
	s.relayAcl.p.Store(policy)
}

// relayCallerAllowed reports whether the BRC-31 identity (compressed key in
// hex) may use the relay.
func (s *Server) relayCallerAllowed(owner string) bool {
	policy := s.relayAcl.p.Load()
	if policy != nil && policy.mode == config.RelayAllowOpen {
		return true
	}
	if s.admin.hasKey(owner) {
		return true
	}
	if policy != nil && policy.mode == config.RelayAllowListed {
		_, ok := policy.listed[owner]
		return ok
	}
	return false
}

// relayAllowMode is the effective mode name, for the service registry detail.
func (s *Server) relayAllowMode() string {
	if policy := s.relayAcl.p.Load(); policy != nil && (policy.mode == config.RelayAllowOpen || policy.mode == config.RelayAllowListed) {
		return policy.mode
	}
	return config.RelayAllowOperator
}

// refuseRelayCaller writes the 403 for a caller relay.allow does not admit.
// The message is fixed and names no mode, key or node state.
func refuseRelayCaller(w http.ResponseWriter) {
	relaysRefused.Inc()
	writeCodedError(w, http.StatusForbidden, "ERR_RELAY_NOT_ALLOWED", "This node does not offer the relay to this identity.")
}
