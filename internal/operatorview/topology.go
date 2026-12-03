package operatorview

import (
	"fmt"
	"io"

	"github.com/BSVanon/Anvil/internal/gossip"
)

// Topology is the operator peer snapshot shared by /admin/node and anvil info.
type Topology struct {
	Peers             []gossip.PeerInfo        `json:"peers"`
	RecentConnections []gossip.ConnectionEvent `json:"recent_connections"`
}

// FromManager takes the full authenticated operator snapshot. Public handlers
// must use gossip.PublicationPolicy instead of this unfiltered view.
func FromManager(manager *gossip.Manager, recentLimit int) Topology {
	if manager == nil {
		return Topology{}
	}
	return Topology{
		Peers:             manager.OperatorPeerList(),
		RecentConnections: manager.RecentConnections(recentLimit),
	}
}

func (t Topology) AddJSON(out map[string]any) {
	out["peers"] = t.Peers
	out["recent_connections"] = t.RecentConnections
}

func (t Topology) WriteText(w io.Writer) {
	_, _ = fmt.Fprintln(w, "Peers:")
	for _, peer := range t.Peers {
		visibility := ""
		if peer.Unlisted {
			visibility = " (unlisted)"
		}
		_, _ = fmt.Fprintf(w, "  %s %s%s\n", peer.Identity, peer.Endpoint, visibility)
	}
	_, _ = fmt.Fprintln(w, "Recent connections:")
	for _, event := range t.RecentConnections {
		_, _ = fmt.Fprintf(w, "  %s %s %s %s\n", event.Timestamp, event.Event, event.Identity, event.Endpoint)
	}
}
