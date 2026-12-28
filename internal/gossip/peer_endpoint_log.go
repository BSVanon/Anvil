package gossip

import "github.com/BSVanon/Anvil/internal/logaddr"

// peerEndpointLogArgs applies the configured address policy when reporting
// a peer frame handler panic on either an inbound or an outbound connection.
func peerEndpointLogArgs(mp *MeshPeer) []any {
	return logaddr.Args("endpoint", mp.Endpoint)
}
