package api

var logLeakAlertTargetValue = logLeakRequestValue{"body", "targets.*", "webhook"}

// Each fixed value names its field and the route behavior it selects.
var logLeakFixedRequestValues = map[logLeakRequestValue]string{
	{"header", "content-type", "application/json"}:         "selects JSON parsing",
	{"header", "content-type", "text/plain"}:               "selects an opaque queue body",
	{"header", "content-type", "application/octet-stream"}: "selects binary transaction input",
	{"header", "accept", "text/event-stream"}:              "selects the OHTTP streaming refusal",
	{"query", "fresh", "1"}:                                "forces a fresh provider lookup",
	{"query", "arc", "true"}:                               "selects the provider submission branch",
	{"query", "limit", "1"}:                                "selects a bounded scope page",
	{"query", "count", "0"}:                                "exercises zero-count validation",
	logLeakAlertTargetValue:                                "selects the configured webhook target",
	{"body", "auth", "brc31"}:                              "selects signed side-car requests",
	{"body", "pricing", "fixed"}:                           "selects fixed side-car pricing",
	{"body", "methods.*", "GET"}:                           "selects a supported side-car forwarding method",
	{"body", "methods.*", "POST"}:                          "selects a supported side-car forwarding method",
	{"body", "advertise", "true"}:                          "enables side-car advertisement",
	{"body", "max_price_sats", "0"}:                        "fixed pricing requires a zero dynamic price cap",
	{"body", "platform", "web"}:                            "selects the Web Push subscription format",
	{"body", "claim.kind", "claim"}:                        "selects a private home claim",
	{"body", "limit", "1"}:                                 "selects a one-item GASP page",
	{"body", "kind", "domain"}:                             "selects domain registration",
	{"body", "type", "data"}:                               "selects the signed data envelope format",
}
