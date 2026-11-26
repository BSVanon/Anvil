package api

import (
	"net/http"
)

// maxChallengeFootprint caps the bytes issueDirectPaymentOffer keeps from the
// request and its payees, 16 KiB. An honest request keeps a few hundred
// bytes; a P2PKH payee script is 50 hex characters. Without the cap the
// offer could keep a request line and Host up to net/http's 1 MiB header
// limit, and a payee script as long as an envelope.
const maxChallengeFootprint = 16 << 10

// challengeFootprint is the number of bytes a payment offer for r keeps from
// the request and payees.
func challengeFootprint(r *http.Request, payees []Payee) int {
	n := len(r.Method) + len(r.Host) + len(r.URL.Path) + len(r.URL.RawQuery)
	for _, p := range payees {
		n += len(p.Role) + len(p.LockingScriptHex)
	}
	return n
}
