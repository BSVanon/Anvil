package api

import "github.com/bsv-blockchain/go-sdk/auth"

var logLeakAlertTargetValue = logLeakRequestValue{Surface: "body", Name: "targets.*", Value: "webhook"}

// Each fixed value names its field and the route behavior it selects.
var logLeakFixedRequestValues = map[logLeakRequestValue]string{
	{Surface: "body", Name: "dry_run", Value: "true"}:                            "selects advertisement revocation fee preview without spending",
	{Surface: "body", Name: "outputs.*.protocol", Value: "wallet payment"}:       "credits the wallet payment output",
	{Surface: "body", Name: "options.acceptDelayedBroadcast", Value: "false"}:    "selects synchronous broadcasting",
	{Surface: "header", Name: "content-type", Value: "application/json"}:         "selects JSON parsing",
	{Surface: "header", Name: "content-type", Value: "text/plain"}:               "selects an opaque queue body",
	{Surface: "header", Name: "content-type", Value: "application/octet-stream"}: "selects binary transaction input",
	{Surface: "header", Name: "accept", Value: "text/event-stream"}:              "selects the OHTTP streaming refusal",
	{Surface: "query", Name: "fresh", Value: "1"}:                                "forces a fresh provider lookup",
	{Surface: "query", Name: "arc", Value: "true"}:                               "selects the provider submission branch",
	{Surface: "query", Name: "limit", Value: "1"}:                                "selects a bounded scope page",
	{Surface: "query", Name: "count", Value: "0"}:                                "exercises zero-count validation",
	logLeakAlertTargetValue:                                                      "selects the configured webhook target",
	{Surface: "body", Name: "auth", Value: "brc31"}:                              "selects signed side-car requests",
	{Surface: "body", Name: "pricing", Value: "fixed"}:                           "selects fixed side-car pricing",
	{Surface: "body", Name: "methods.*", Value: "GET"}:                           "selects a supported side-car forwarding method",
	{Surface: "body", Name: "methods.*", Value: "POST"}:                          "selects a supported side-car forwarding method",
	{Surface: "body", Name: "advertise", Value: "true"}:                          "enables side-car advertisement",
	{Surface: "body", Name: "max_price_sats", Value: "0"}:                        "fixed pricing requires a zero dynamic price cap",
	{Surface: "body", Name: "platform", Value: "web"}:                            "selects the Web Push subscription format",
	{Surface: "body", Name: "claim.kind", Value: "claim"}:                        "selects a private home claim",
	{Surface: "body", Name: "limit", Value: "1"}:                                 "selects a one-item GASP page",
	{Surface: "body", Name: "kind", Value: "domain"}:                             "selects domain registration",
	{Surface: "body", Name: "type", Value: "data"}:                               "selects the signed data envelope format",

	{Surface: "body", Name: "messageType", Value: string(auth.MessageTypeCertificateResponse)}:                                                "sends the requested certificate proof",
	{Surface: "body", Name: "certificates.*.revocationOutpoint", Value: "0000000000000000000000000000000000000000000000000000000000000000.0"}: "selects the gate fixture’s allowed unrevocable certificate",
	{Surface: "body", Name: "version", Value: auth.AUTH_VERSION}:                                                                              "selects the BRC-104 handshake version (§6.5)",
	{Surface: "body", Name: "messageType", Value: string(auth.MessageTypeInitialRequest)}:                                                     "starts the BRC-104 handshake (§6.5)",
}
