package gossip

import "github.com/BSVanon/Anvil/internal/envelope"

// BroadcastEnvelope sends an envelope to all interested peers.
// Called by the API layer when a new envelope is submitted via HTTP.
func (m *Manager) BroadcastEnvelope(env *envelope.Envelope) {
	m.broadcastEnvelopeTo(env, false, sendEnvelope)
}

func (m *Manager) broadcastEnvelopeTo(env *envelope.Envelope, membersOnly bool, path sendPath) {
	// Respect no_gossip / private flags — neither is pushed to peers.
	// (private additionally blocks the pull + unauthenticated read paths.)
	if env.NoGossip || env.Private || m.localServiceHeartbeatRestricted(env) {
		return
	}

	hash := envelope.HashEnvelope(env.Topic, env.Pubkey, env.Payload, env.Timestamp)
	m.seenMu.Lock()
	m.seen[hash] = struct{}{}
	m.seenMu.Unlock()

	raw, err := env.Marshal()
	if err != nil {
		return
	}
	floor := envelope.EgressPublicOK
	if m.store != nil {
		if origin, stored := m.store.StoredOriginFor(env); stored {
			floor = origin.Floor
		}
	}
	m.forwardToInterestedSet("", env.Topic, raw, floor, membersOnly, path)
}

// A heartbeat cannot have an extension removed after signing. Suppress
// previously signed local advertisements whenever the node is restricted.
func (m *Manager) localServiceHeartbeatRestricted(env *envelope.Envelope) bool {
	return env.Topic == "mesh:heartbeat" && (m.Unlisted() || m.allowlist.enabled()) &&
		normalizeIdentity(env.Pubkey) == normalizeIdentity(m.localIdentity) && env.HeartbeatHasServices()
}
