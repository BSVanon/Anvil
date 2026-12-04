package main

import (
	"strings"

	"github.com/BSVanon/Anvil/internal/netguard"
)

// doctorBSVNodeChecks reports local name checks for header peers. In all mode
// every check is skipped because the proxy resolves names; a skipped peer is
// neither reachable nor unreachable and cannot create an all-peers failure.
type doctorBSVNodeResult struct {
	issues, checked, reachable, skipped int
}

func doctorBSVNodeChecks(nodes []string) doctorBSVNodeResult {
	result := doctorBSVNodeResult{}
	for _, node := range nodes {
		if !netguard.LocalDNSAllowed() {
			skip("BSV node name check skipped (net.proxy_mode all: the proxy resolves names): %s", node)
			result.skipped++
			continue
		}
		result.checked++
		host := strings.Split(node, ":")[0]
		if canResolve(host) {
			pass("BSV node reachable: %s", node)
			result.reachable++
		} else {
			warn("BSV node unreachable: %s (fallback — sync uses another peer)", node)
		}
	}
	if result.checked > 0 && result.reachable == 0 {
		fail("no BSV peer reachable — header sync cannot proceed")
		result.issues = 1
	}
	return result
}
