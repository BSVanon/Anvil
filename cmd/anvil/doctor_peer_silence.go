package main

import (
	"strings"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/doctor"
)

// printPeerSilenceDoctor names each watched mesh peer (ops.watch_peers) that has
// gone silent and returns 1 when the mesh.peer_silence row warns, else 0. The
// row is absent without a watch list, so a node that sets none prints nothing.
func printPeerSilenceDoctor(results []doctor.Result) int {
	for _, result := range results {
		if result.ID != doctor.PeerSilenceID || result.Status != doctor.StatusWarn {
			continue
		}
		peers, _ := result.Fields["silent_peers"].([]any)
		for _, peer := range peers {
			if key, ok := peer.(string); ok {
				warn("watched mesh peer %s is silent (ops.watch_peers, ops.peer_silence_after)", key)
			}
		}
		return 1
	}
	return 0
}

// peerWatchWanted reports whether ops.watch_peers names a peer other than this
// node. The node's own key is never watched, so a list holding only it asks for
// nothing.
func peerWatchWanted(ops config.OpsConfig, self string) bool {
	self = strings.ToLower(strings.TrimSpace(self))
	for _, peer := range ops.WatchedPeers() {
		if peer != self {
			return true
		}
	}
	return false
}
