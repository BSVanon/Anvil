# Anvil v3.10.1 release notes

- BRC-31 request verification accepts escaped paths with en-US header order only when all signed names are HTTP tokens and their en-US order differs from byte order. SDK 4.1.1 calls `localeCompare` without a locale, so other locales can order names differently. For nonmultipart Content-Type, the SDK trims whitespace before the semicolon and Anvil checks the Go value, which preserves that whitespace. The en-US check requires the full multipart Content-Type with its boundary and the exact body bytes.
