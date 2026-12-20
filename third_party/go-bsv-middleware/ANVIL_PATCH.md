# Middleware source

Copied from the Go module cache for [go-bsv-middleware v0.16.7](https://github.com/bsv-blockchain/go-bsv-middleware/tree/v0.16.7).

For BRC-104 requests, authenticate the full multipart/form-data Content-Type as SDK 4.1.1 does. On signature refusal, retry the legacy stripped Content-Type using the same signed body bytes. Other request types and the payment middleware use the upstream behavior.

The copy includes upstream unit tests. The published test-only private key uses short string literals that preserve its bytes. Examples, the TypeScript harness, and the separate conformance suites with key-bearing vectors are omitted.
