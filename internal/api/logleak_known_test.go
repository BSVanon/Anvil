package api

import "github.com/BSVanon/Anvil/internal/testlog"

func knownLogLeak(kind, detail, owner string) testlog.Known {
	return testlog.Known{Finding: testlog.Finding{Surface: "log", Kind: kind}, Detail: detail, Owner: owner}
}

var logLeakKnown = map[string][]testlog.Known{
	"GT-7/POST /broadcast/success/inner": {
		knownLogLeak("txid", "OHTTP broadcast mempool acceptance", "G2a"),
	},
	"GT-7/POST /broadcast/helper error/inner": {
		knownLogLeak("txid", "OHTTP broadcast mempool acceptance before ARC refusal", "G2a"),
	},
	"GT-7/POST /broadcast/success": {
		knownLogLeak("txid", "broadcast mempool acceptance", "G2a"),
	},
	"GT-7/POST /broadcast/helper error": {
		knownLogLeak("txid", "broadcast mempool acceptance before ARC refusal", "G2a"),
	},
	"GT-15": {{Finding: testlog.Finding{Surface: "body", Kind: "upstream"}, Detail: "planted opted-in public detail", Owner: "1.1"}},
}

// These are individual probes, so a change to one route cannot excuse a hit
// on the next. The SDK emits the path at Debug for unauthenticated requests.
var ()
