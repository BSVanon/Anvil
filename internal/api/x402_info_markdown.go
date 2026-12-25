package api

import "github.com/BSVanon/Anvil/internal/chainnet"

func x402InfoMarkdown() string {
	md := `# Anvil Node x402 Protocol

## How to pay for data on this node

This node accepts HTTP 402 micropayments in Bitcoin SV (BSV).

### Discovery
` + "GET `/.well-known/x402`" + ` — returns endpoints with prices in satoshis.
` + "GET `/.well-known/x402-info`" + ` — this document (JSON with Accept: application/json).

### Payment Method: BRC-121
1. Discover pricing via ` + "`/.well-known/x402`" + `.
2. Receive 402 with ` + "`x-bsv-sats`" + ` (price) and ` + "`x-bsv-server`" + ` (node identity key) headers.
3. A BRC-42 wallet derives a one-time key from the node's identity key, pays it the price, and broadcasts the payment.
4. Resend the request with ` + "`x-bsv-nonce`" + `, ` + "`x-bsv-time`" + `, ` + "`x-bsv-beef`" + `, ` + "`x-bsv-sender`" + ` and ` + "`x-bsv-vout`" + `.
5. Node checks the payment against its own derivation, confirms the network accepted it, and returns the response with a receipt.
This pays only the node's own price. An app's passthrough or split price is paid with Direct Payment below instead.

### Payment Method: Direct Payment
1. Discover pricing via ` + "`/.well-known/x402`" + `.
2. Build a BSV transaction paying the node's payee script the required satoshis.
3. Send request with ` + "`X-Bsv-Payment`" + ` header containing the raw tx (hex or base64).
4. Node verifies outputs, broadcasts to ARC, returns response with receipt.

### Payment Method: Payment Channel (bsv-channel/v1)
Listed in ` + "`payment_methods`" + ` only while the operator has channels enabled. The deposit is a 2-of-2 output with a refund lock; each request is paid by a signed split that raises the node's share.
1. Open a channel at ` + "`POST /.well-known/bsv-channel/v1/open`" + ` (BRC-31 authenticated); the terms are at ` + "`/.well-known/bsv-channel/v1/terms`" + ` and the 402 names them in ` + "`x-bsv-channel-terms`" + ` with ` + "`x-bsv-channel-accept: 1`" + `.
2. Send the request with ` + "`x-bsv-channel`" + ` (channel id), ` + "`x-bsv-channel-seq`" + `, ` + "`x-bsv-channel-amount`" + ` (the cumulative amount to the node) and ` + "`x-bsv-channel-sig`" + `.
3. The node answers with ` + "`x-bsv-channel-balance`" + ` (the credit left) or refuses with a draft code in ` + "`x-bsv-channel-error`" + `; a refused update is never debited.
4. Either side closes at ` + "`POST /.well-known/bsv-channel/v1/close`" + ` with the latest split; the node closes on its own before the refund lock.
Send one payment method per request: a channel update with a BRC-121 or Direct Payment header is refused.

### Removed: X402-Proof Scheme
This node removed the deprecated X402-Proof scheme in v3.7.0 (the ` + "`X402-Challenge`" + ` and ` + "`X402-Proof`" + ` headers). An ` + "`X402-Proof`" + ` header is never verified and never pays. On its own it gets 402 ` + "`ERR_PROOF_PAYMENT_UNAVAILABLE`" + `, and a valid ` + "`X-Bsv-Payment`" + `, BRC-121 payment or tip credential sent with it is refused rather than accepted (BRC-121 gets 400 ` + "`ERR_BRC121_MIXED_METHODS`" + `). Send one payment method per request: BRC-121 or Direct Payment above.

### Authentication
BRC-31 mutual authentication via secp256k1 identity keys.
BRC-42 key derivation for payment address generation.

### Settlement
All payments settle on BSV ` + string(chainnet.Active().Network) + `. Non-custodial — funds go directly to payees.
No stablecoins. No facilitator servers. Payment channels settle on chain through the node's own close.
`
	return md
}
