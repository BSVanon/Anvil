package api

import "github.com/BSVanon/Anvil/internal/config"

func init() {
	RegisterPaidEndpoint(PaidEndpoint{
		Method: "POST", Path: "/relay/q",
		Description: "Queue an owner relay request after BRC-31 authentication. Payment applies after the free allowance.",
		Available:   relayPriced,
	})
}

func relayPriced(s *Server) bool {
	relay := s.relayOrNil()
	return relay != nil && relay.PriceSats() > 0 && s.paymentGate != nil &&
		s.relayAcl.p.Load().admitsCustomers(config.AllowOperator)
}
