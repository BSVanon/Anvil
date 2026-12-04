package api

import (
	"net/http"

	"github.com/BSVanon/Anvil/internal/counters"
)

// countPayment records one verified direct payment on the traffic counters:
// a paid request, and the sats it paid the node. Earnings are what reached
// the node's own payee, never an app's share. They are operator-only
// (counters.OperatorView): no public route reads them.
func countPayment(r *http.Request, receipt *X402Receipt) {
	counters.Paid.Inc()
	counters.Earn("direct", nodeEarned(r, receipt))
}

// countBRC121Payment counts a BRC-121 payment at the one point it is durably
// accepted, when the node wallet has recorded it: the request path and the
// sweep both end there, so a retry, a sweep or a crash recovery of the same
// payment never counts it twice. Its node coverage is what it paid the node.
func countBRC121Payment(p *brc121Payment) {
	counters.Paid.Inc()
	counters.Earn("brc121", p.sats)
}

func countBRC105Payment(sats int) {
	counters.Paid.Inc()
	counters.Earn("brc105", uint64(sats))
}

// nodeEarned is the sum of the outputs of receipt's payment that pay the
// node's payee script, as recorded for this request (nodePrice). It is 0 when
// the node charged nothing on the route, or the payment went only to an app.
func nodeEarned(r *http.Request, receipt *X402Receipt) uint64 {
	if receipt == nil {
		return 0
	}
	np, _ := r.Context().Value(nodePriceKey{}).(*nodePrice)
	if np == nil || len(np.script) == 0 {
		return 0
	}
	return receipt.totals[string(np.script)]
}
