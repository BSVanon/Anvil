# Anvil v3.10.1 release notes

- Matching BRC-105 retries on `/upload` and `/renew` with the same raw query return `409 ERR_PAYMENT_OUTCOME_UNCERTAIN` with `Retry-After` while the original is tracked and its reply window and derivation prefix are live. The usual checks apply if the 4,096-entry tracker was full when the original settled or if its reply window or prefix has expired. A `/renew` retry can receive `503 ERR_STORAGE_BUSY` with `Retry-After` while the original holds the advertisement lock.
- BRC-31 request verification accepts escaped paths with en-US header order only when all signed names are HTTP tokens and their en-US order differs from byte order. SDK 4.1.1 calls `localeCompare` without a locale, so other locales can order names differently. For nonmultipart Content-Type, the SDK trims whitespace before the semicolon and Anvil checks the Go value, which preserves that whitespace. The en-US check requires the full multipart Content-Type with its boundary and the exact body bytes.
- Automatic-update status includes the precise result, release eligibility time when known, and a fixed message.
- Every route exposes `Retry-After` to browser clients through CORS.
