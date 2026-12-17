package api

import (
	"encoding/hex"
	"encoding/json"

	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/BSVanon/Anvil/internal/gossip"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
)

type meshHeartbeat struct {
	Node         string   `json:"node"`
	Version      string   `json:"version"`
	Height       uint32   `json:"height"`
	Peers        int      `json:"peers"`
	Topics       []string `json:"topics"`
	APIURL       string   `json:"api_url"`
	PrivatePeers []string `json:"private_peers"`
}

// CanonicalMeshIdentity returns a compressed public key in lowercase hex,
// or an empty string if the identity cannot be parsed.
func CanonicalMeshIdentity(identity string) string {
	key, err := ec.PublicKeyFromString(identity)
	if err != nil {
		return ""
	}
	return hex.EncodeToString(key.Compressed())
}

// MeshPeerIdentities returns the heartbeat and live gossip identities used by
// /mesh/nodes. A SHIP registration alone provides no mesh evidence.
func (s *Server) MeshPeerIdentities() map[string]struct{} {
	view := s.publicationPolicy.PublicPeerView()
	identities := make(map[string]struct{}, len(view.Peers))
	self := CanonicalMeshIdentity(s.identityPub)
	add := func(identity string) {
		if canonical := CanonicalMeshIdentity(identity); canonical != "" && canonical != self {
			identities[canonical] = struct{}{}
		}
	}
	for _, peer := range view.Peers {
		add(peer.Identity)
	}
	s.forEachMeshHeartbeat(view, func(env *envelope.Envelope, _ meshHeartbeat) {
		add(env.Pubkey)
	})
	return identities
}

func (s *Server) forEachMeshHeartbeat(view gossip.PublicPeerView, visit func(*envelope.Envelope, meshHeartbeat)) {
	if s.envelopeStore == nil {
		return
	}
	envs, err := s.queryPublicEnvelopes(heartbeatTopic, 100, 0)
	if err != nil {
		return
	}
	seen := make(map[string]bool)
	for _, env := range envs {
		if !view.AllowsIdentity(env.Pubkey) || env.Private || seen[env.Pubkey] || env.Pubkey == s.identityPub {
			continue
		}
		seen[env.Pubkey] = true // newest heartbeat per identity
		var hb meshHeartbeat
		if json.Unmarshal([]byte(env.Payload), &hb) == nil {
			visit(env, hb)
		}
	}
}
