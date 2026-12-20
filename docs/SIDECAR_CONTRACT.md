## Decision points

A side-car registry entry may bind hosted declarative overlay lookup services
through `lookup_services` (`ls_…`), hosted declarative overlay topic managers
through `admission_topics` (`tm_…`). Each name has at
most one binding of its kind. The node checks the bindings at load and reload.
Changing bindings leaves topic declarations, fingerprints, and SHIP/SLAP
advertising as they were. Adding a filter later does not re-filter outputs
already stored.

Envelope filters are not part of this release.

The node sends JSON with `Content-Type: application/json` by POST to these paths
under the entry's `base_path`. Each HTTP call has a three-second deadline,
including reading the reply. The byte limits apply to the complete JSON bodies.
Each binding uses the entry's `max_concurrent` as its concurrency limit.
The node connects only to the entry's loopback HTTP address and refuses
redirects. A transport failure, timeout, non-2xx status, malformed reply, or
reply over its cap makes the decision unavailable.

| Path | Request | Reply | Request cap | Reply cap |
| --- | --- | --- | --- | --- |
| `/anvil/lookup` | `{"service":"ls_example","query":{}}` with the client's BRC-24 query value | `{"outpoints":["<64-hex-txid>.<vout>"]}`, up to 1,000 strings | 64 KiB | 256 KiB |
| `/anvil/admit` | `{"topic":"tm_example","txid":"<txid>","outputs":[0,2],"beef":"<base64 Atomic BEEF>"}` | `{"admit":[2]}` with unsigned 32-bit output indexes | Base64-encoded size of 16 MiB of Atomic BEEF, plus JSON framing and output indexes | 64 KiB |

Lookup returns a standard BRC-24 output list hydrated by the node from currently
admitted outpoints in that service's topic. Unknown outpoints are omitted.
Admission applies the intersection of the declared rules' outputs and the
returned indexes. Empty arrays are valid. An unavailable lookup or admission
filter produces a retryable 503 on its HTTP route. GASP backs off the affected
topic while the admission filter is unavailable. An admission request over its
cap produces a non-retryable `topic_tx_beef_too_large` refusal on submit. GASP
skips the oversized item and continues the page.

The decision calls use the same `X-Anvil-Sidecar-*` signature as forwarded
requests. `X-Anvil-Sidecar-Signature` carries `v1=` followed by the lowercase
HMAC-SHA256 digest in hex. The key is the stored hex text of that entry's secret.
The signed string is the following fields joined by single LF characters, with
no trailing LF. Use the escaped path as sent, including the base path.

    POST
    <escaped path>
    <empty query>
    <empty identity>
    0
    false
    <empty payment txid>
    <X-Anvil-Sidecar-Request-Id>
    <X-Anvil-Sidecar-Timestamp, Unix seconds>
    <lowercase SHA-256 of the exact JSON body, hex>

Caller identity and payment metadata are empty or zero because these are
node-initiated decisions. A verifier should check the signature and freshness
with the same 60-second clock skew window as the forwarding scheme.
