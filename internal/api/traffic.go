package api

import "github.com/BSVanon/Anvil/internal/counters"

// TrafficConfig wires the traffic counters (internal/counters) into the
// status routes.
type TrafficConfig struct {
	// Registry is the node's counter set. Nil uses counters.Default.
	Registry *counters.Registry
	// Public is [stats] public_traffic: whether public /stats may carry the
	// traffic block at all. The block also needs the node to be open and
	// listed (publicTrafficView).
	Public bool
}

func (t TrafficConfig) registry() *counters.Registry {
	if t.Registry != nil {
		return t.Registry
	}
	return counters.Default
}

// publicTrafficView is the traffic block of public /stats, or nil. It is
// shown only when [stats] public_traffic is on AND the node publishes its
// topology: not closed (an allowlist), not unlisted. A node with no mesh
// manager publishes nothing. The view is family totals from completed
// hours: no earnings, no per-topic, per-identity or per-peer figure.
func (s *Server) publicTrafficView() *counters.PublicView {
	if !s.traffic.Public || s.gossipMgr == nil || !s.publicationPolicy.PublicPeerView().PublishTopology {
		return nil
	}
	view := s.traffic.registry().Public()
	return &view
}

// operatorTrafficView is everything the counters hold, earnings included.
// Only authenticated operator routes may call it.
func (s *Server) operatorTrafficView() counters.OperatorView {
	return s.traffic.registry().Operator()
}
