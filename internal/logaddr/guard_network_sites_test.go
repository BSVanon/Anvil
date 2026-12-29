package logaddr

import (
	"go/ast"
	"go/format"
	"go/token"
	"strings"
	"testing"
)

// These fixtures check the diagnostic that each network sink emits. The
// module scan also follows tainted inputs to each sink from its callers.
func TestLogPrivacyNetworkSiteFixtures(t *testing.T) {
	fixtures := []struct {
		site      logSite
		arguments string
	}{
		{logSite{"gossip/allowlist.go", "peer rejected: insufficient bond"}, `"direction", "outbound", "error_class", netguard.ErrorClass(err)`},
		{logSite{"gossip/census.go", "private census tag unavailable"}, `"error_class", netguard.ErrorClass(err)`},
		{logSite{"gossip/handlers_catchup.go", "catch-up envelope store fault, page stopped"}, `"error_class", netguard.ErrorClass(err)`},
		{logSite{"gossip/handlers_connect.go", "catch-up requested"}, `"topic_count", len(topics)`},
		{logSite{"gossip/handlers_data.go", "envelope store fault, envelope not taken"}, `"error_class", netguard.ErrorClass(err)`},
		{logSite{"gossip/handlers_data.go", "envelope refused at ingest dropped"}, `"future_timestamp", errors.Is(err, envelope.ErrFutureTimestamp)`},
		{logSite{"gossip/handlers_data.go", "envelope store error"}, `"error_class", netguard.ErrorClass(err)`},
		{logSite{"gossip/handlers_msg.go", "failed to encode message forward"}, `"error_class", netguard.ErrorClass(err)`},
		{logSite{"gossip/handlers_msg.go", "failed to sign message for forwarding"}, `"error_class", netguard.ErrorClass(err)`},
		{logSite{"gossip/handlers_msg_policy.go", "home resolution failed, treating recipient as unadvertised"}, `"error_class", netguard.ErrorClass(err)`},
		{logSite{"gossip/handlers_msg_policy.go", "forwarded message store failed"}, `"error_class", netguard.ErrorClass(err)`},
		{logSite{"gossip/home_claims.go", "private home sync interrupted"}, `"error_class", netguard.ErrorClass(err)`},
		{logSite{"gossip/manager_connect.go", "mesh peer identity did not match advertisement"}, `"direction", "outbound"`},
		{logSite{"gossip/manager_connect.go", "peer rejected: insufficient bond"}, `"inbound", mp.Direction == "inbound", "error_class", netguard.ErrorClass(verifyErr)`},
		{logSite{"gossip/manager_connect.go", "inbound peer interest announce failed"}, `"error_class", netguard.ErrorClass(announceErr)`},
		{logSite{"gossip/manager_connect.go", "peer identity refused: not in [mesh] allowed_peers"}, `"inbound", direction == "inbound"`},
		{logSite{"gossip/manager_preauth.go", "inbound peer accept failed"}, `"error_class", netguard.ErrorClass(err)`},
		{logSite{"gossip/manager_seed.go", "seed peer connect failed, retrying"}, `"error_class", netguard.ErrorClass(err), "retry_in", delay, "consecutive_fails", consecutiveFails`},
		{logSite{"gossip/manager_seed.go", "class peer configuration refused"}, `"self_connection", errors.Is(err, errSelfConnection)`},
		{logSite{"gossip/mesh_cap.go", "mesh peer refused: at max_peers cap"}, `"inbound", target.Direction == "inbound", "max_peers", m.maxPeers`},
		{logSite{"gossip/transport_log.go", "mesh transport closed"}, `"inbound", peer.Direction == "inbound", "reason", code`},
		{logSite{"headers/sync.go", "header fallback peer failed"}, `"peer_index", index`},
		{logSite{"p2p/blockfetcher.go", "found tx with reversed hash"}, ``},
		{logSite{"p2p/peer.go", "handshake: ignoring"}, ``},
		{logSite{"p2p/peer.go", "connected"}, `"transport", "p2p"`},
		{logSite{"p2p/peer.go", "tx: ignoring unexpected"}, ``},
		{logSite{"p2p/peer.go", "tx: ignoring"}, ``},
		{logSite{"p2p/txfetcher.go", "p2p tx fetch failed on existing peer, reconnecting"}, ""},
		{logSite{"p2p/txfetcher.go", "p2p connect failed"}, `"peer_index", index`},
		{logSite{"p2p/txfetcher.go", "p2p tx fetch failed"}, `"peer_index", index`},
	}
	var sites []logSite
	expected := make(map[logSite]string)
	for _, fixture := range fixtures {
		sites = append(sites, fixture.site)
		expected[fixture.site] = fixture.arguments
	}
	checkLogSites(t, sites, func(t *testing.T, call *ast.CallExpr, site logSite, positions *token.FileSet) {
		checkLogSiteArguments(t, call, positions, expected[site])
	})
}

func checkLogSiteArguments(t *testing.T, call *ast.CallExpr, positions *token.FileSet, want string) {
	t.Helper()
	var args strings.Builder
	for i, arg := range call.Args[fixtureLogMessageIndex(call)+1:] {
		if i != 0 {
			args.WriteString(", ")
		}
		if err := format.Node(&args, positions, arg); err != nil {
			t.Fatal(err)
		}
	}
	if got := args.String(); got != want {
		t.Errorf("%s: log arguments = %s, want %s", positions.Position(call.Pos()), got, want)
	}
}
