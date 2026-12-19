package api

import (
	"net/http"

	"github.com/BSVanon/Anvil/internal/config"
)

// SetRelayAccess installs relay.allow and relay.allowed_identities. An empty
// or unknown mode means "operator".
func (s *Server) SetRelayAccess(mode string, identities []string) {
	s.relayAcl.set(mode, config.AllowOperator, identities)
}

func (s *Server) relayCallerAllowed(owner string) bool {
	allowed, _ := s.relayAcl.p.Load().admission(owner, s.admin, config.AllowOperator)
	return allowed
}

// relayAllowMode is the effective mode name, for the service registry detail.
func (s *Server) relayAllowMode() string {
	return s.relayAcl.p.Load().effectiveMode(config.AllowOperator)
}

// refuseRelayCaller writes the 403 for a caller relay.allow does not admit.
// The message is fixed and names no mode, key or node state.
func refuseRelayCaller(w http.ResponseWriter) {
	relaysRefused.Inc()
	writeCodedError(w, http.StatusForbidden, "ERR_RELAY_NOT_ALLOWED", "This node does not offer the relay to this identity.")
}
