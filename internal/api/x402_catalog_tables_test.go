package api

// The route classification tables the x402 catalog scan reads.

// paymentWrappers are the route wrappers that put a handler behind the payment
// gate, so the route can answer 402 and must be priced in /.well-known/x402.
var paymentWrappers = map[string]bool{"openRead": true, "authOrPay": true, "authOrPayBinary": true}

// freeWrappers are wrappers known not to take payment. A handler built only
// from these (or a bare handler or function literal) is classified as free.
var freeWrappers = map[string]bool{
	"cors": true, "openPublic": true, "requireAuth": true, "requireAuthSSE": true,
	"messageboxRateLimit": true, "brc31CORS": true,
}

// unclassifiedAllowed lists the Handle/HandleFunc calls the scan cannot
// classify today, as "file|pattern expression", each with the reason it is not
// a paid route. Anything else the scan cannot classify fails the test: a new
// route must be written so the scan can read it, or be added here with a reason.
var unclassifiedAllowed = map[string]string{
	"admin_doctor_discovery.go|pattern": "mountPaidRoute delegates to the mux; the scan checks each caller's pattern and payment wrapper",

	"admin_routes.go|pattern":                                 "operator sub-mux registration, selectively reauthorized after a scoped match",
	"certgate_payments.go|pattern":                            "a private matcher mux over the paid catalog for [certgate.payments]; never served",
	"admin_auth.go|\"/admin\"":                                "operator routes behind operator auth",
	"admin_auth.go|\"/admin/\"":                               "operator routes behind operator auth",
	"brc31_member_gasp.go|\"/member/requestSyncResponse\"":    "BRC-31 mutual auth between members, not payment",
	"brc31_member_gasp.go|\"/member/requestForeignGASPNode\"": "BRC-31 mutual auth between members, not payment",
	"certgate.go|\"/gateway/sites\"":                          "certificate-gated gateway routes, not payment",
	"certgate.go|\"/gateway/sites/\"":                         "certificate-gated gateway routes, not payment",
	"brc31_messagebox.go|\"/.well-known/auth\"":               "BRC-31 handshake and authenticated messagebox",
	"brc31_messagebox.go|\"/sendMessage\"":                    "BRC-31 authenticated messagebox",
	"brc31_messagebox.go|\"/listMessages\"":                   "BRC-31 authenticated messagebox",
	"brc31_messagebox.go|\"/acknowledgeMessage\"":             "BRC-31 authenticated messagebox",
	"brc31_messagebox.go|\"/messages/session\"":               "BRC-31 authenticated messagebox",
	"brc31_messagebox.go|\"/permissions/quote\"":              "BRC-31 authenticated messagebox",
	"brc31_messagebox.go|\"/admin\"":                          "operator routes behind BRC-31 or operator auth",
	"brc31_messagebox.go|\"/admin/\"":                         "operator routes behind BRC-31 or operator auth",
	"brc31_messagebox.go|\"/messages/home\"":                  "BRC-31 authenticated messagebox",
	"brc31_messagebox.go|pattern":                             "helper that mounts an already-chosen pattern on the BRC-31 sub-mux",
	"queue_owner.go|\"/queues/create\"":                       "BRC-31 authenticated queue owner route, not payment",
	"queue_owner.go|\"/queues/rotate\"":                       "BRC-31 authenticated queue owner route, not payment",
	"queue_owner.go|\"/queues/revoke\"":                       "BRC-31 authenticated queue owner route, not payment",
	"queue_owner.go|\"/queues/list\"":                         "BRC-31 authenticated queue owner route, not payment",
	"queue_owner.go|\"/queues/options\"":                      "BRC-31 authenticated queue owner route, not payment",
	"pool_owner.go|\"/pools/create\"":                         "BRC-31 authenticated pool owner route, not payment",
	"pool_owner.go|\"/pools/publish\"":                        "BRC-31 authenticated pool owner route, not payment",
	"pool_owner.go|\"/pools/list\"":                           "BRC-31 authenticated pool owner route, not payment",
	"pool_owner.go|\"/pools/remove\"":                         "BRC-31 authenticated pool owner route, not payment",
	"pool_owner.go|\"/pools/delete\"":                         "BRC-31 authenticated pool owner route, not payment",
	"pool_owner.go|\"/pools/fallback\"":                       "BRC-31 authenticated pool owner route, not payment",
	"storage_find.go|\"/.well-known/auth\"":                   "refusal on a node with no wallet, which cannot answer the BRC-31 handshake; not payment",
	"storage_find.go|\"/find\"":                               "BRC-31 authenticated storage read, not payment",
	"storage_find.go|\"/list\"":                               "BRC-31 authenticated storage read, not payment",
	"storage_find.go|\"/upload\"":                             "BRC-31 authenticated storage upload, priced per request by its handler (storage_paid.go), as POST /relay/q is",
	"storage_find.go|\"/renew\"":                              "BRC-31 authenticated storage renewal, priced per request by its handler (storage_paid.go), as POST /relay/q is",
	"feed_owner.go|\"/feeds/create\"":                         "BRC-31 authenticated feed owner route, not payment",
	"feed_owner.go|\"/feeds/list\"":                           "BRC-31 authenticated feed owner route, not payment",
	"feed_owner.go|\"/feeds/delete\"":                         "BRC-31 authenticated feed owner route, not payment",
	"feed_owner.go|\"/feeds/issue\"":                          "BRC-31 authenticated feed owner route, not payment",
	"feed_owner.go|\"/feeds/revoke\"":                         "BRC-31 authenticated feed owner route, not payment",
	"feed_owner.go|\"/feeds/rotate\"":                         "BRC-31 authenticated feed owner route, not payment",
	"feed_owner.go|\"/feeds/members\"":                        "BRC-31 authenticated feed owner route, not payment",
	"feed_owner.go|\"/feeds/post\"":                           "BRC-31 authenticated feed owner route, not payment",
	"feed_owner.go|\"/feeds/posts\"":                          "BRC-31 authenticated feed owner route, not payment",
	"feed_owner.go|\"/feeds/unpost\"":                         "BRC-31 authenticated feed owner route, not payment",
	"cors_preflight.go|pattern":                               "test probe that checks a pattern's CORS preflight, serves nothing",
}
