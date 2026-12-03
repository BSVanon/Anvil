package gossip

import "github.com/BSVanon/Anvil/internal/counters"

// countRelayedEnvelope records one relayed envelope: once, if it reached at
// least one peer (sendApplication returned nil), not once per peer and not
// on failure. Reaching a public-class or open peer counts into the public
// family. Reaching a private-class peer or a closed-mesh member counts into
// the operator-only twin: private traffic never counts into a public
// family, and an envelope that reached both counts in both. Presence beats
// are not traffic.
func countRelayedEnvelope(path sendPath, topic string, reachedPublic, reachedProtected bool) {
	if path != sendEnvelope || topic == "mesh:heartbeat" {
		return
	}
	if reachedPublic {
		counters.Relayed.Inc()
	}
	if reachedProtected {
		counters.RelayedPrivate.Inc()
	}
}
