package api

import "github.com/BSVanon/Anvil/internal/config"

// The storage upload and renewal routes are handler-priced: each request pays
// the file's size times its retention (storage_paid.go), never under the
// advert floor, which is the price the gate lists for the route (cmd/anvil
// sets it at startup). /.well-known/x402 lists both on a node that charges
// for storage, with that floor as the minimum (handlerPricedPaths in
// x402_catalog.go marks them price_is_minimum). A node with storage off, or
// limited to the operator or priced at 0 (the operator's subsidy), lists neither.

const storageHandlerPricedNote = "handler-priced: the listed price is the least a request costs (the advert floor); each request is priced from its file size and retention, as POST /quote answers"

// storagePriced reports whether the node charges for storage and can take the
// payment. With no payment gate a priced route answers 503, so it is not
// listed (and never at price 0). Both routes sit behind the wallet-backed
// BRC-31 mount, the condition the storage service listing uses: a node with
// no wallet answers them 503 even when app payments keep its gate, so it
// lists neither. The gate must also take the node's own payment: with
// earnings off or no payment-script store (payment_earnings_guard.go) the
// node's payee is stripped, a gate kept for app payments has none, and a
// priced storage request answers 503 ERR_STORAGE_PAYMENT_UNAVAILABLE.
func storagePriced(s *Server) bool {
	state := s.storageInstalled()
	return s.messageboxBRC31 && state.active() && !state.drainingState() && state.opts.PricePerGBMonthSats > 0 &&
		s.paymentGate != nil && s.paymentOff == "" && s.paymentGate.payeeScriptHex != "" &&
		s.storageAcl.p.Load().admitsCustomers(config.AllowOpen)
}

func init() {
	RegisterPaidEndpoint(PaidEndpoint{Method: "POST", Path: "/upload", Available: storagePriced,
		Description: "Pay for an upload authorization for a file of fileSize bytes held retentionPeriod minutes (BRC-31 authenticated; POST /quote gives the price)",
		Note:        storageHandlerPricedNote})
	RegisterPaidEndpoint(PaidEndpoint{Method: "POST", Path: "/renew", Available: storagePriced,
		Description: "Pay to extend one of the caller's stored files by additionalMinutes (BRC-31 authenticated)",
		Note:        storageHandlerPricedNote})
}
