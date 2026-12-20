# Middleware source

Copied from the Go module cache for [go-bsv-middleware v0.16.7](https://github.com/bsv-blockchain/go-bsv-middleware/tree/v0.16.7).

For BRC-104 requests, authenticate the full multipart/form-data Content-Type as SDK 4.1.1 does. On signature refusal, the byte-order check retries the legacy stripped Content-Type using the same signed body bytes.

[BRC-104 §6.8](https://github.com/bitcoin-sv/BRCs/blob/master/peer-to-peer/0104.md#68-signature-preimage-calculation-for-http-request-messages) specifies “canonical lexicographic order by lowercase header name.” The Go SDK uses byte order. The TypeScript SDK 4.1.1 calls `localeCompare` without a locale, so the order varies with the runtime locale. For the lowercase HTTP token alphabet, en-US sorts punctuation as `` _-!.'*&#%`^+|~$ `` before digits and letters. Byte order starts with `` !#$%&'*+-. ``, then digits, then `` ^_` ``, then letters, then `|~`. Thus `x-bsv-a_` precedes `x-bsv-a0` in en-US order. Digits and lowercase letters retain their relative order.

BRC-104 §6.7.1 says that the path “must be serialized as UTF-8 bytes with a length prefix.” It leaves percent-encoding unspecified. The TypeScript SDK signs the escaped pathname. The Go SDK signs the decoded path.

For nonmultipart Content-Type, SDK 4.1.1 trims whitespace from the media type. The Go SDK preserves whitespace before the semicolon, and both Anvil orders use that Go value. For `text/plain ; charset=utf-8`, SDK 4.1.1 signs `text/plain` and Anvil checks `text/plain` followed by a space.

Anvil first checks the decoded path and bytewise header order. After signature refusal it also checks the escaped pathname with en-US ordering only when all signed header names use the HTTP token alphabet and their en-US order differs from byte order. The en-US check uses the full multipart Content-Type with the boundary and requires the signed body to match the bytes read by the handler. The empty-JSON `{}` substitution in BRC-104 §6.7.3 is accepted only in byte order. With identical orders, the same signed path bytes can describe different request targets under the two interpretations. Anvil uses only the decoded form in that case. The verifier performs at most three signature checks.

The copy includes upstream unit tests. The published test-only private key uses short string literals that preserve its bytes. Examples, the TypeScript harness, and the separate conformance suites with key-bearing vectors are omitted.
