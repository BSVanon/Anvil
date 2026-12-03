package gossip

import "github.com/BSVanon/Anvil/internal/logaddr"

// peerEndpointLogArgs is the log attribute for mp's endpoint. An inbound
// peer's endpoint is the socket address it connected from, so it goes through
// logaddr and is left out under the default log.client_addresses = off. An
// outbound peer's endpoint is one this node dialed (configured or advertised)
// and is logged as is.
func peerEndpointLogArgs(mp *MeshPeer) []any {
	if mp.Direction == "inbound" {
		return logaddr.Args("endpoint", mp.Endpoint)
	}
	return []any{"endpoint", mp.Endpoint}
}
