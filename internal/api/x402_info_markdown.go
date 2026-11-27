package api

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

### Removed: X402-Proof Scheme
This node removed the deprecated X402-Proof scheme in v3.7.0 (the ` + "`X402-Challenge`" + ` and ` + "`X402-Proof`" + ` headers). An ` + "`X402-Proof`" + ` header is never verified and never pays. On its own it gets 402 ` + "`ERR_PROOF_PAYMENT_UNAVAILABLE`" + `, and a valid ` + "`X-Bsv-Payment`" + `, BRC-121 payment or tip credential sent with it is refused rather than accepted (BRC-121 gets 400 ` + "`ERR_BRC121_MIXED_METHODS`" + `). Send one payment method per request: BRC-121 or Direct Payment above.

### Authentication
BRC-31 mutual authentication via secp256k1 identity keys.
BRC-42 key derivation for payment address generation.

### Settlement
All payments settle on BSV mainnet. Non-custodial — funds go directly to payees.
No stablecoins. No payment channels. No facilitator servers.
`
	return md
}
