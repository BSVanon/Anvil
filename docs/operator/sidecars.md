# Operator guide to side-cars

A side-car is an HTTP service you run on the same machine as Anvil. Anvil health
checks it and routes `/svc/<name>/` to it, applying the entry's authentication and
payment rules before forwarding paid work. The node runs no service code itself.
Without a configured entry, the node has no side-car routes, probes or grants.

## Configure the registry

Manage registrations through the operator API or the `anvil sidecar` CLI.
| Operator API | CLI | Operation |
| --- | --- | --- |
| `GET /admin/sidecars` | `anvil sidecar list` or `anvil sidecar status [name]` | Read registrations and health. |
| `POST /admin/sidecars` | `anvil sidecar add entry.json` | Add a registration. |
| `PUT /admin/sidecars/{name}` | `anvil sidecar set <name> entry.json` | Replace a registration, preserving its secret. |
| `DELETE /admin/sidecars/{name}` | `anvil sidecar remove <name>` | Retire a registration and remove its secret. |

Add and set take one JSON entry up to 1 MiB. Use `--config` to pick the
node and `--json` for structured output. The CLI and doctor use the configured
loopback API and check the configured certificate when native TLS is active.
Use `anvil sidecar secret <name>` or `anvil sidecar rotate-secret <name>`
locally for credentials. Operator listings omit the upstream and internal
paths. Doctor reports configured registrations and uses a read-only local
fallback when the API is unavailable.

At first install, pass `--sidecars /path/to/registry.json` to `install.sh` or
`anvil deploy`. Supply the registry array described below. The installer
validates it before changing the host and installs it in the effective
`node.data_dir` with mode `0600` and daemon ownership. For bound topics or
lookups, place their declarations in the node's data directory before
deployment.

Installer input is a UTF-8 JSON array of up to 16 entries with unique
names. The normalized installer input is limited to 65,536 bytes. Unknown
fields and explicit null values are refused. Use the operator API or CLI for
subsequent changes.

The node keeps registrations, credentials and decision bindings together in
`sidecar-state.json` under `node.data_dir`. It commits each update as a single
atomic replacement. Removing a registration removes its credential in the
same update. Reusing a name creates a new credential. A Set preserves the
credential. Give each service only its own secret via private configuration.

On the first v3.10.2 start with v3.10.1 data, Anvil reads the legacy registry,
credentials, pending intent, saved decision bindings and retirements under the
registry lock. It resolves pending operations against the committed registry
and archives the original files in a dated `sidecar-v3101-backup-…` directory
under `node.data_dir`. A local credential rotation can also trigger migration
before the first start. A restart resumes an interrupted migration. The
backup contains credentials. Keep it private like the live state. Upgrades are
forward-only. Downgrading to software that expects the old files is unsupported.

The state file is a regular, daemon-owned `0600` file. The daemon keeps an empty
`sidecar-state.json.present` marker in the data directory after the first save.
A missing state file on that node, or a damaged or unreadable state file,
stops side-car forwarding and pauses affected decisions. At startup,
when the previous bindings are unknown, Anvil pauses hosted decisions until
the state is readable. CLI doctor and `GET /admin/doctor` report
`sidecar.state_file` with a fixed reason code.

To recover, preserve the damaged file for diagnosis. Stop Anvil and restore
a known-good v3.10.2 state file from a private backup with its original
ownership and mode, then start Anvil. A permissions-only failure can be fixed
by restoring daemon ownership and mode `0600`. Anvil checks the file about once
a second and resumes when it can load valid state. The dated v3.10.1 archive
contains the original inputs to migration. If it is your only backup, use a
separate data directory with v3.10.2 and the matching hosted declarations to
migrate those inputs and restore the resulting state. Registrations and
credentials then reflect the archive date.

| Field | JSON type | Default | Accepted values |
| --- | --- | --- | --- |
| `name` | string | Required | 1–32 characters. Start with a lowercase ASCII letter or digit. The rest may also include hyphens. |
| `upstream` | string | Required | `http://127.0.0.1:<port>` or `http://[::1]:<port>`, port 1–65535 with no leading zeros. Supply the origin alone. |
| `base_path` | string | `"/"` | Absolute path on the upstream, at most 128 bytes, subject to path checks below. |
| `methods` | array of strings | `["GET", "POST"]` | Unique values from `GET`, `POST`, `PUT`, `PATCH`, `DELETE`. An empty list allows no service methods. Anvil handles CORS preflight. |
| `auth` | string | `"brc31"` | `"none"` or `"brc31"`. |
| `pricing` | string | `"fixed"` | `"fixed"` or `"sidecar"`. The latter requires `auth: "brc31"`. |
| `price_sats` | integer | `0` | 0–100,000,000 satoshis. Must be zero for side-car pricing. |
| `max_price_sats` | integer | `0` | Must be zero for fixed pricing. Required at 1–100,000,000 for side-car pricing. |
| `timeout_secs` | integer | `15` | 1–120 seconds. |
| `max_body_bytes` | integer | `1048576` | 1–8,388,608 request bytes. |
| `max_response_bytes` | integer | `4194304` | 1–33,554,432 response bytes. |
| `max_concurrent` | integer | `32` | 1–512 concurrent forwards per entry. Also bounds concurrent calls per decision binding. |
| `health_path` | string | `"/health"` | Absolute path on the upstream, at most 128 bytes, subject to the same checks as `base_path`. Independent of `base_path`. |
| `advertise` | boolean | `true` | Whether to publish this entry in side-car discovery. |
| `description` | string | `""` | Up to 140 printable Unicode characters. May be published in discovery. |
| `request_headers` | array of strings | Empty | Additional client headers to send to the worker. |
| `response_headers` | array of strings | Empty | Additional worker headers to return to the client. |
| `stream` | string | `"none"` | `"none"` or `"response"`. |
| `websocket` | boolean | `false` | Enable HTTP/1.1 WebSocket upgrades for an unpriced entry with `auth: "none"`. |
| `websocket_origins` | array of strings | `[]` | Up to 16 additional HTTP or HTTPS origins for WebSocket handshakes, each up to 512 bytes. Use scheme and host with an optional port. |
| `max_stream_secs` | integer | `300` | Maximum stream lifetime in seconds. 1–3600, or 0 for the default. |
| `stream_idle_secs` | integer | Up to `30` | Maximum seconds between stream activity. 1 through the effective `max_stream_secs`, or 0 for the smaller of 30 and the stream lifetime. |
| `max_streams` | integer | `8` | Concurrent stream slots per entry. 1–64, or 0 for the default. |
| `events` | array of strings | Empty | Unique family names from the event feed below. |
| `scopes` | array of strings | Empty | Unique grants from the scopes table below. |
| `lookup_services` | array of strings | Empty | Locally declared and hosted `ls_…` services, each bound at most once across the registry. |
| `admission_topics` | array of strings | Empty | Locally declared and hosted `tm_…` topics, each bound at most once across the registry. |
| `control_rate` | integer | `50` | Scoped control calls per second for this entry. 1–1,000, or 0 for the default. |
| `control_burst` | integer | `100` | Scoped control-call burst for this entry. 1–10,000, or 0 for the default. |
| `decision_timeout_ms` | integer | `3000` | Timeout of one lookup, admission or envelope decision call, in milliseconds. Also how long a failed admission decision pauses the topic. 100–30,000, or 0 for the default. |
| `health_interval_secs` | integer | `15` | Seconds between health probes. 1–3,600, or 0 for the default. |
| `health_timeout_secs` | integer | `3` | Timeout of one health probe. 1–60 and no longer than the effective interval, or 0 for 3 seconds (shortened to the interval when that is shorter). |
| `lookup_request_bytes` | integer | `65536` | Largest lookup decision request the node sends. 1,024–1,048,576, or 0 for the default. A larger one fails the lookup with 503. |
| `lookup_response_bytes` | integer | `262144` | Largest lookup decision reply the node reads. 1,024–4,194,304, or 0 for the default. |
| `lookup_max_outpoints` | integer | `1000` | Most outpoints a lookup decision may return. 1–10,000, or 0 for the default. |
| `client_rate_per_min` | integer | `0` (unlimited) | Forwards per minute allowed for each client of this entry. 1–600,000, or 0 for no limit. A `brc31` entry counts each verified identity; an `auth: "none"` entry counts each client address (an IPv6 client by its /64). Over the limit the node answers 429 `ERR_SIDECAR_CLIENT_RATE` with `Retry-After: 1` and forwards nothing. Addresses are never logged. **Behind a reverse proxy**, an `auth: "none"` entry sees the proxy's address for every client unless `api.trust_proxy` (and `api.trust_proxy_hops`) name the proxy, so all clients then share one bucket and one noisy client throttles the rest. Set those keys before setting this field. The operator (admin identity or token) is never counted: the entry is already free to them, and a shared bucket must not lock them out. Up to 4,096 clients per entry are tracked; the one unseen longest is forgotten first, and a forgotten client starts again with a full burst, which takes 4,096 other clients inside the time one burst takes to refill. |
| `client_burst` | integer | `10` | Forwards one client may send at once. 1–1,000, or 0 for 10. Allowed only with `client_rate_per_min`. |

This complete entry assumes a service listening on port 9100 that returns a
2xx from `GET /health`. It grants only chain-tip events and sets a fixed price.

```json
[
  {
    "name": "example-service",
    "upstream": "http://127.0.0.1:9100",
    "base_path": "/v1",
    "methods": ["GET", "POST"],
    "auth": "brc31",
    "pricing": "fixed",
    "price_sats": 10,
    "max_price_sats": 0,
    "timeout_secs": 15,
    "max_body_bytes": 1048576,
    "max_response_bytes": 4194304,
    "max_concurrent": 32,
    "health_path": "/health",
    "advertise": true,
    "description": "Example local service",
    "events": ["chain.tip"],
    "scopes": [],
    "lookup_services": [],
    "admission_topics": []
  }
]
```

## Forwarded requests and receipts

Anvil appends the escaped path below `/svc/<name>` to `base_path` and preserves
the raw query. A request to `/svc/example-service/items?limit=2` goes to
`/v1/items?limit=2` in the example. Dot segments, backslashes, encoded slashes or
backslashes, encoded percent signs and control characters in path segments are
refused. Configured paths also reject any occurrence of `..`. All connections
stay on the configured loopback origin. Anvil does not follow redirects.

The node checks health immediately after loading an entry and then every 15
seconds, with a 3-second timeout (`health_interval_secs` and
`health_timeout_secs` change both). A 2xx marks the entry healthy. It requires
health and a free slot before quoting or settling a payment, and holds the slot
through forwarding. By default Anvil buffers and bounds request and response bodies.
Priced paths bound request buffering before settlement and use a forwarding
deadline for the upstream exchange. A slow exchange can return 504.

The client headers carried upstream are `Content-Type`, `Accept`,
`Accept-Language`, `If-None-Match`, `If-Modified-Since` and `User-Agent`.
Response headers carried back are `Content-Type`, `Cache-Control`, `ETag`,
`Last-Modified`, `Content-Language` and `Content-Disposition`. Headers
nominated by `Connection` are excluded from these lists.

`request_headers` and `response_headers` extend those allowlists independently.
Set either field in the entry JSON passed to `anvil sidecar add` or
`anvil sidecar set`, or to the corresponding admin API write. Read them with
`anvil sidecar list --json`, `anvil sidecar status <name> --json` or
`GET /admin/sidecars`. When replacing an entry, omit a list or pass `[]` to
clear it. Both fields live in `sidecar-state.json` with the registration.

For byte ranges, set `"request_headers": ["Range"]` and include
`"Content-Range"` in `response_headers`. A worker's `206 Partial Content`
then carries its `Content-Range` and partial body. For redirects and created
resources, include `"Location"` in `response_headers`. Anvil passes one
relative `Location` without an authority when it resolves to a path under
`/svc/<name>/`. An absolute URL must have a path under `/svc/<name>/` and match
the scheme, host and numeric port of `node.public_url`. Anvil compares DNS
names in canonical ASCII and compares IP literals by address. An empty `node.public_url`
allows only relative values.
Anvil drops out-of-scope, malformed or repeated values while preserving the
status and body.

Each list accepts up to 16 distinct HTTP field names and 1,024 total name
bytes. Matching is case-insensitive. Anvil refuses `Authorization`, `Cookie`,
`Set-Cookie`, `Cookie2`, `Set-Cookie2`, `X-App-Token`, `Proxy-*`, `X-BSV-*`,
`X-Anvil-*`, `X402-Challenge`, `X402-Proof`, `X402-Receipt`,
`Payment-Signature`, `Payment-Required`, `Payment-Response`,
`WWW-Authenticate`, `Authentication-Info`, `X-Accel-Redirect`, `Refresh`,
`Access-Control-*`, `Host`, `Content-Length` and the hop-by-hop fields
`Connection`, `Keep-Alive`, `TE`, `Trailer`, `Transfer-Encoding`, `Upgrade`
and `HTTP2-Settings`. The `X-BSV-*` prefix covers the payment fields in
[BRC-105 §§5.2 and 6.5](https://github.com/bitcoin-sv/BRCs/blob/87bdb5898a2718025c8b52f60af7d825c65b02ae/payments/0105.md#52-payment-headers).
`X402-Challenge` is an x402 payment header referenced in
[BRC-120 §1](https://github.com/bitcoin-sv/BRCs/blob/87bdb5898a2718025c8b52f60af7d825c65b02ae/payments/0120.md#1-scope).
Names nominated by a `Connection` header are excluded in either direction.
Refused header names and list sizes return `ERR_SIDECAR_INVALID_HEADERS`.

With a response list enabled, the worker headers selected for forwarding can
take up to 32 field lines and 8 KiB in total, including the default fields,
repeated values and their HTTP field-line separators. Anvil refuses an oversized
reply before copying its headers or body. Nodes with `[content] serve = "scoped"`
answer every upstream failure with the node's neutral 404, even when both header
lists are empty. A paid request that fails this way keeps its payment receipt
header.

Anvil sets these signed request headers.

| Header | Value |
| --- | --- |
| `X-Anvil-Sidecar-Identity-Key` | Verified identity key as compressed public-key hex, or `unknown`. Local decision requests use an empty value. |
| `X-Anvil-Sidecar-Satoshis-Paid` | Actual satoshis paid to the node in decimal, or `0`. |
| `X-Anvil-Sidecar-Payment-Accepted` | `true` for an accepted payment, otherwise `false`. |
| `X-Anvil-Sidecar-Payment-Txid` | Payment transaction ID, or empty. |
| `X-Anvil-Sidecar-Request-Id` | Random request ID, 32 hexadecimal characters. |
| `X-Anvil-Sidecar-Timestamp` | Unix seconds in decimal. |
| `X-Anvil-Sidecar-Signature` | `v1=` followed by the lowercase hexadecimal HMAC-SHA256. |

The signature input is UTF-8. Join the following fields in order with a single
LF byte between fields, keeping empty fields and omitting a final LF.

```text
method
escaped upstream path without query
raw query without the leading ?
identity key
decimal satoshis paid
accepted (true or false)
payment txid
request ID
decimal Unix timestamp
lowercase hex SHA-256 of the raw body
```

Use the stored lowercase hex secret **as text** for the HMAC key. Before
trusting any fields, hash the received body, reconstruct the input from the
received request, reject CR or LF within a field, require the timestamp to be
within 60 seconds of the local clock, and compare the signature in constant
time. Verify the accepted flag and amount before performing paid work. Use the
payment transaction ID to make paid work idempotent.

## Streaming and WebSocket tunnels

Set `"stream": "response"` to flush SSE events and other HTTP response chunks
as they arrive. Anvil authenticates the caller and settles any payment before
starting the response. BRC-31-authenticated HTTP callers receive a buffered,
signed response because its signature covers the complete response body.
Operator-token requests and payments without a BRC-31 response signature can
receive live chunks. [BRC-104 §§6.4 and 6.9](https://github.com/bitcoin-sv/BRCs/blob/87bdb5898a2718025c8b52f60af7d825c65b02ae/peer-to-peer/0104.md#69-signature-preimage-calculation-for-http-response-messages).

On an unpriced entry with `auth: "none"`, `"stream": "response"` also allows
Anvil to stream the upload directly to the worker without the buffered request
size cap. These uploads have no Anvil side-car signature because it covers the
complete request body. Authenticated and payment requests that need a body
signature or payment binding stay subject to `max_body_bytes`. HTTP responses
remain subject to `max_response_bytes`.

Set `"websocket": true` to allow a WebSocket upgrade on a `GET` route of an
unpriced entry with `auth: "none"`. Anvil carries WebSocket frames in both
directions. The side-car implements any BRC-103 authentication on the socket
itself. [BRC-103 §5.2](https://github.com/bitcoin-sv/BRCs/blob/87bdb5898a2718025c8b52f60af7d825c65b02ae/peer-to-peer/0103.md#52-transports).

A handshake with an `Origin` header must match the origin of `node.public_url`
or a configured `websocket_origins` value. Anvil forwards the accepted header
to the worker. Clients that omit the header may also connect.
[RFC 6455 §10.2](https://www.rfc-editor.org/rfc/rfc6455#section-10.2).

HTTP streams and WebSocket tunnels share 64 live slots per node and the configured
`max_streams` slots per entry. Requests reserve an entry's `max_concurrent` slot
at admission and take a stream slot when forwarding starts. If stream capacity
fills during settlement, an accepted payment still gets one buffered attempt.
The lifetime and idle timeouts apply in both directions. Removing or editing an
entry closes its active streams. A payment accepted during retirement gets one
attempt with the configuration admitted before settlement. A failure after HTTP
headers have been sent ends the connection. A scoped node sends its neutral 404
for upstream failures it detects before sending headers.

The header allowlists and exclusions above apply in both directions,
including to the WebSocket upgrade. Anvil passes the WebSocket fields
needed for the handshake and any negotiated subprotocol. The tunnel uses
WebSocket frames without extensions. HTTP credential and payment headers stay
on the side of the connection that supplied them.

When loading v3.10.1 state, Anvil drops newly prohibited names from the header
allowlists. Doctor names the affected entries and fields. Admin writes reject
those names.

## Authentication, pricing and discovery

`auth: "brc31"` uses the node's mutual authentication endpoint and forwards
the verified identity. It requires a node wallet. An operator using that
entry can be represented by the node identity when no BRC-31 identity is present.
`auth: "none"` forwards `unknown`. Operator-authorized requests bypass payment.

- **Fixed price.** `price_sats: 0` is free. At a positive price the node
  can accept BRC-105 on authenticated routes, BRC-121, or a direct payment,
  according to its payment configuration and readiness.
- **Per-request price.** Set `pricing: "sidecar"`, `auth: "brc31"`, a positive
  `max_price_sats` and `price_sats: 0`. An unpaid request is forwarded with
  an unpaid receipt. The service may answer normally, or return 402 with
  exactly one `X-Anvil-Sidecar-Price` header. Send canonical decimal digits,
  with no sign or leading zero, from 1 through `max_price_sats`. Anvil
  replaces that reply with its own BRC-105 challenge. Retry with the same
  authenticated identity, method, target, forwarded headers and body, plus
  the payment. The node forwards the settled retry with the signed receipt.

The client can receive 402 with an available payment challenge, or
`ERR_PAYMENT_REQUIRED` when the payment fails to match the bound quote or
cover the price. Standard payment validation, replay and recovery answers
also apply. A BRC-105 payment whose wallet outcome is uncertain can return
503 `ERR_PAYMENT_OUTCOME_UNCERTAIN` with `Retry-After`. A concurrent check
of the same payment returns 409 with that code. Retry the identical payment
on the identical request to claim its one paid attempt after recovery. A route the
node cannot settle or offer returns 503 `ERR_SIDECAR_PAYMENT_UNAVAILABLE`.
An invalid upstream quote, or a 402 on a regular forward, becomes 502
`ERR_SIDECAR_UNAVAILABLE`. An accepted payment buys one attempt, including
when the upstream fails. See the [payment reference](../PAYMENTS.md).

**Large payments (multipart).** On `auth: "brc31"` entries, fixed-price and
`pricing: "sidecar"` alike, a BRC-105 challenge advertises
`X-BSV-Payment-Transports: header, multipart`, so `@bsv/sdk` 4.1.1 can pay
more than 8 KiB as a BRC-118 multipart form. The node checks the signature
over the whole form, unwraps it, and forwards only the original body, with
the Content-Type the header transport sends for the same call (no parameters;
none for an untyped empty body). The service sees the same request either
way and never sees the payment part. The payment is bound to what the service
is asked to do: the method, escaped path, raw query, forwarded headers and
body digest, in the entry's current generation, and for `pricing: "sidecar"`
to the price the service quoted. The paid retry is charged that price and is
not quoted again, so a service that requotes, stops quoting or answers
differently after the 402 does not change the charge; its answer to the paid
forward is the one attempt. A challenge stays header-only for a request with
an empty typed body, or exactly `{}` under a JSON type, because the SDK's
form of those calls is not the quoted request; an SDK payment over 8 KiB then
fails before it pays. Edit a priced entry while no challenge is outstanding:
an edit starts a new generation, and a paid retry quoted before it is refused
with `402 ERR_PAYMENT_REQUIRED` before settlement on either transport. A signed
payment form that reaches an `auth: "none"` entry (one changed after its
challenge) is refused with `400 ERR_MALFORMED_PAYMENT` and never forwarded.
A signed form whose first part is named `x-bsv-payment` is a payment form
(BRC-118 §4.3, §4.5) and is handled as a payment, not forwarded; any other
form is forwarded unchanged, under the entry's own `max_body_bytes`. When the
node's disk has room for a header payment's record but not the largest
multipart one, the challenge is header-only, as before v3.10.2; when it can
record none (the payment recovery store full, read-only, or a file in place
of its directory), a BRC-105-only entry answers
`503 ERR_SIDECAR_PAYMENT_UNAVAILABLE` and a fixed-price entry on a node with a
direct or BRC-121 rail answers a `402` with that offer alone. Bug fix: v3.10.1
issued a header challenge on a read-only store, or one with a file in place
of its directory, and then refused the paid request with
`503 ERR_PAYMENT_RECORDING` after the payer had sent the payment; it now
answers as on a full store (see the [payment reference](../PAYMENTS.md#large-brc-105-payments)).
A free entry, or one that takes no BRC-105 payment, keeps its own
`max_body_bytes` for every form, a payment form included: a longer one is
refused with `413` unread, as before v3.10.2.

**Reader-pays content.** `/content` is free to read. To charge readers for
content, serve it from a side-car under `/svc/<name>/` with a positive
`price_sats`, or with `pricing: "sidecar"` for a price per item. The node
settles each payment before it forwards the request. If the same items should
not also be free at `/content`, set `[content] serve = "off"`. Or set
`"scoped"`, which serves only the transaction folder and the tracked origins
(see the [API reference](../API_REFERENCE.md)).

On an open, listed node, an entry that can take payment appears in
`/.well-known/x402` with `advertise: true`. Discovery lists one
`/svc/<name>/...` row per method. Dynamic entries list their maximum price
with `price_varies` and `price_is_maximum` both true. Set `advertise: false`
to hide the listing while leaving the route available.

## Discovery

Open, listed nodes publish configured advertised entries in
`/.well-known/anvil` and healthy advertisements in signed mesh heartbeats.
`GET /mesh/nodes` omits services by default.
`GET /mesh/nodes?include=services` includes available advertisements.
`GET /mesh/nodes?service=<name>` returns only nodes advertising that name
and includes their services. Supply one valid side-car name. The complete
query is limited to 1,024 bytes.

Nodes with `mesh.closed`, a nonempty `mesh.allowed_peers`, or `mesh.unlisted`
omit their service advertisements from every heartbeat and from public
discovery, including `/.well-known/x402`. A peer can relay a legacy
heartbeat without learning any local service names from a restricted node.

## Loopback control listener

Anvil opens a separate IPv4 listener when any entry has an event or scope grant.
It binds to `127.0.0.1` at the API port plus 1000, if that is a valid port. To
choose another port, put `{"listen":"127.0.0.1:9080"}` in
`sidecar-control.json` in the data directory. Use a regular file of at most
65,536 bytes. Restart to change an active
listener's address. The listener closes when the last grant is removed.

For a control request send exactly one each of `X-Anvil-Sidecar-Name`,
`X-Anvil-Sidecar-Timestamp`, `X-Anvil-Sidecar-Request-Id` and
`X-Anvil-Sidecar-Signature`. Use decimal Unix seconds within 60 seconds of
the node's clock and a fresh ID of 16–64 hexadecimal characters for each call,
including a retry. The listener tracks up to 10,000 live IDs per entry across
events and scoped calls, comparing IDs case-insensitively.

For events, join these fields with LF and no final LF as above, then use the
same HMAC key convention and `v1=` signature format.

```text
anvil-sidecar-request/v1
method
escaped request path without query
raw query without the leading ?
side-car name
decimal Unix timestamp
request ID
lowercase hex SHA-256 of the raw body
```

For scoped API calls, use `anvil-sidecar-scoped-request/v2` as the first line
and send the signature with the prefix `v2=`. Include the body digest as
`X-Anvil-Sidecar-Body-SHA256`. Append one signed line per header in this order
using the lowercase name, an equals sign and a Go-quoted string
(`strconv.Quote`). Trim spaces and tabs from each value. Encode missing or
empty values as `""`. Duplicate values are rejected.

```text
content-type=""
last-event-id=""
x-includes-off-chain-values=""
x-topics=""
```

The listener verifies the scoped signature, grant and replay ID before
buffering the body, then checks the body digest before dispatch. Scoped calls
are limited to 50 requests per second per entry with a burst of 100
(`control_rate` and `control_burst` change both), two
concurrent body reads per entry, 64 MiB of buffered request bodies across the
node and eight open streams per entry. Body limits depend on the route.
Requests without a declared length have a further 64 KiB cap.

## Event feed

Use signed `GET /sidecar/v1/events`. Grant families individually in `events`.
The journal runs only while a family is granted somewhere in the registry.
Each grant covers the whole family, including private metadata where present.

| Family | Event `data` |
| --- | --- |
| `envelope.stored` | `topic`, `hash`, `signer`, `private`. |
| `message.received` | `recipient`, `message_id`. |
| `watch.tx` | Watched `address` and the observed or spending `txid`. |
| `overlay.admitted` | `topic`, `txid`, `outputs` (newly committed indexes, up to 1,000), and `truncated` when capped. |
| `payment.received` | Registered `route` pattern, `sats`, `txid` for node routes. Side-car payments arrive in the signed forward. |
| `chain.tip` | Tip `height` and `hash`. |
| `chain.reorg` | New tip `height`, `hash` and reorg `depth`. |
| `overlay.spent` | `topic`, `txid` and `vout` of an admitted output that was spent, and the `spending_txid`. Reported once, after the submit that spent it returns success: a submit that fails (a refused broadcast, a failed commit) or panics reports nothing, the retry that commits reports once, and resubmitting a transaction already applied reports nothing more. If a commit fails after the broadcast went out, the overlay has already dropped the spent output and that spend is never reported. An output admitted in two topics gives one event per topic. |
| `storage.stored` | `hash` (the content's SHA-256), `size` in bytes and `expiry` in Unix seconds, when an upload is kept. An upload the node deletes because its advert could not be minted reports nothing; one whose advert is minted but not yet submitted is kept, and reports. |
| `storage.renewed` | The same three fields, with the new `expiry`, when a renewal is admitted. A renewal whose answer was lost and is admitted later reports once, when it is admitted. |
| `storage.expired` | The same three fields, when the expiry pass removes an object. A manual delete reports nothing. Objects that expire while the node is stopped report nothing. |

`overlay.spent` and `overlay.admitted` carry no closed-network marker: they
report the topic and nothing about where the output came from. A side-car that
republishes these events to the public must filter by topic itself.

The four families added in v3.10.2 carry exactly the fields above. They never
carry file content, an uploader's identity, a client address or a payment. A
family nobody is granted never reaches the journal, and a journal with none of
these grants records and answers as it did before.

Each event has `seq`, Unix-second `time`, `family` and `data`. Send
`after` as the last scanned sequence (exclusive, default 0), `limit` as 1–1,000
matches (default 100), `wait` as 0–30 seconds (default 0), and optionally
`families` as a comma-separated list of granted families. Omitting `families`
selects all grants. Use at most four concurrent reads per entry.

Persist the returned `next` alongside `epoch` after processing a page. The
node scans at most 10,000 records per read, so `next` can advance even if
`events` is empty. The `sidecar-events` journal keeps up to 1,000,000 events
for up to seven days, with a 10,000-event ingest queue; the node keys
`sidecar.events_max`, `sidecar.events_retention_days` and
`sidecar.events_queue` change them (see below). `dropped` counts
losses observed since daemon start and resets on restart. A stored record
that does not parse is skipped, not the journal: it is counted in `dropped`,
logged once per open or prune with `ERR_SIDECAR_JOURNAL_SKIP`, and the good
records and the cursor stay. Only LevelDB files that cannot be read at all
reset the journal (`ERR_SIDECAR_JOURNAL_RESET`). An increase
indicates a gap. Reconcile local state after a gap or journal epoch change.

A cursor older than `oldest - 1` or beyond the journal high-water mark gets
410 `ERR_SIDECAR_CURSOR_EXPIRED` with `oldest` and `epoch`. After reconciling
state, resume with `after = oldest - 1` to include the first retained event.
Use the same recovery when a successful page reports a new epoch.

## Scopes

Only the following powers can be granted. Grant each explicitly using the
`scopes` list. Removing a grant ends affected open streams.

| Scope | Granted routes or operations |
| --- | --- |
| `publish` | `POST /data` to publish signed envelopes. |
| `overlay_submit` | `POST /submit` and `POST /overlay/submit`. |
| `broadcast` | `POST /broadcast`. |
| `private_read` | `GET /data`, `/data/subscribe`, `/topics`, `/topics/{topic…}`, `/identity/{pubkey}` and `/stats`. Includes private data where those routes expose it. |
| `admin_read` | Admin GET routes for node, settings, sites (including scope and DNS), peers, upgrade status, doctor, topics, topic rules, transaction folder, storage status/files/blocklist, OHTTP status and channel metadata. |
| `admin_write` | Admin writes for site registration, pins and scope limits, peer rosters, declared topics and topic rules, and the transaction folder. A roster edit that would reopen a closed mesh is refused. |
| `watch` | `POST /mempool/watch` and `DELETE /mempool/watch`, to add and remove watched addresses (see below). |

Wallet and channel spending, private keys, restart, upgrade changes, settings
writes, side-car management, messaging, queue administration, payment recovery,
key rotation, storage unblock and other storage admin writes are never
grantable. All routes outside the explicit allowlist remain outside these
grants.

### The `watch` scope

An entry with `watch` adds addresses with `POST /mempool/watch` and removes
them with `DELETE /mempool/watch`, each with the body
`{"addresses":["<P2PKH address>", …]}`. It reads nothing else of the watch
list through the grant. **The list itself is public on a default node.**
`GET /mempool/watch`, `/mempool/watch/history` and `/mempool/watch/subscribe`
are open read routes, so every address a side-car adds becomes visible to
anyone who can read them, together with its hits. Grant `watch` only knowing
that. Addresses added this way also appear in the `watch.tx` feed for any
side-car granted that family.

- **Cap.** One entry keeps at most 100 claimed addresses
  (`maxSidecarWatchAddresses`). A request that would pass the cap, or that
  holds an address that does not parse or more than 100 addresses, is refused
  whole and adds nothing. A body over 64 KiB is refused earlier, by the
  side-car layer, with 413 `ERR_SIDECAR_BODY_TOO_LARGE`.
- **Answers reveal nothing about the operator's list.** Success is
  `{"added":n,"watching":m}` or `{"removed":n,"watching":m}`, where `watching`
  is this entry's own claims. The answers, the counts and the cap refusal are
  the same whether or not the operator or another entry already watches an
  address. The operator's own watches take no room in the cap.
- **Claims.** An entry ends only its own claims. An address stays watched while
  the operator or another entry still wants it. If the operator removes an
  address, the address is no longer watched and every entry's claim on it ends.
- **Lifetime.** The list is in memory, as the operator's is: a restart clears
  both. Removing an entry, or taking the `watch` scope away from it, ends its
  claims: the addresses nobody else wants are unwatched at once, and an entry
  that later takes the same name starts empty. A registry state fault (an
  unreadable or damaged state file) is not a removal: it keeps every watch and
  claim as it was, and the recovery that restores the entries finds them intact.
- **Errors.** Fixed codes `ERR_SIDECAR_WATCH_REQUEST` (400),
  `ERR_SIDECAR_WATCH_LIMIT` (422) and `ERR_SIDECAR_WATCH_UNAVAILABLE` (503, the
  watcher is off). Without the scope the call is refused as for any ungranted
  route.
- The operator's own watches and routes are unchanged.

## Overlay decisions

Bind declared, hosted lookup services with `lookup_services` and declared,
hosted topics with `admission_topics`. The node sends signed requests under
`base_path` using the same forwarding signature and an unpaid receipt. Each
decision call has a 3-second timeout (`decision_timeout_ms`).

- **Lookup.** The node sends `POST /anvil/lookup` with JSON `service` and the
  caller's `query`. Return a 2xx with `{"outpoints":[]}` or up to 1,000
  outpoint strings in the form `<64-hex-txid>.<vout>`. The node checks topic
  membership, skips unknown outpoints and builds the BEEF answer. The
  request cap is 64 KiB and the response cap is 256 KiB
  (`lookup_request_bytes`, `lookup_response_bytes`, `lookup_max_outpoints`).
  If the bound service cannot answer, lookups return 503 with `Retry-After: 3`.
- **Admission.** The node runs topic rules first. It sends `POST /anvil/admit`
  with JSON fields `topic`, `txid`, `outputs` (candidate indexes) and
  `beef` (base64 Atomic BEEF). Return a 2xx with `{"admit":[]}` or the
  unsigned 32-bit indexes to keep in that array. Anvil intersects the reply
  with the topic's candidates. Adding a filter applies to new admissions.
  The BEEF cap is 16 MiB and the response cap is 64 KiB. An oversized
  decision request gets 422 `topic_tx_beef_too_large` on submit. A missing
  or failing filter refuses new submissions with `Retry-After: 3` and
  pauses sync for that topic alone.

Admission calls share a 144 MiB node-wide byte budget for BEEF and the
decision request built from it. A submit that cannot get budget in time can
retry. Sync for bound topics materializes at most two GASP pages at a time
node-wide, subject to the same budget.

## Envelope filters

Use `envelope_topics` to bind exact data topic names to one side-car each.
Any data topic name can be bound; it needs no topic declaration or rule pin.
Reserved and internal topics cannot be bound: the mesh's own topics
(`mesh:heartbeat`, `mesh:blocks`, `anvil:catalog`, `anvil:mainnet`) and the
node's own publications, such as the tracked-tip feed `ordtip:v1`. Setting
or loading such a binding is refused with the fixed message "envelope_topics
cannot name a reserved or internal topic".

For `POST /data` and incoming mesh envelopes on a bound topic, Anvil sends
the validated signed envelope as JSON in a signed, unpaid
`POST /anvil/admit-envelope` request under the entry's `base_path`. Return
`{"admit":true}` to let normal checks proceed or `{"admit":false}` to veto.
The decision deadline is three seconds.

Anvil refuses an envelope if the filter vetoes it, times out, or cannot
answer. Anvil never admits it unfiltered. For `POST /data`, the node
returns 503 `ERR_SIDECAR_FILTER_UNAVAILABLE` and `Retry-After: 3` in
each case. Mesh refusals are dropped without storing or forwarding the
envelope.

- **Size.** The request cap is 1 MiB, counted from the envelope's fields at
  their widest JSON encoding before the request is built. A larger envelope
  can never pass, so its refusal is permanent: `POST /data` returns 413
  `ERR_SIDECAR_FILTER_ENVELOPE_TOO_LARGE` with no `Retry-After`, and the
  mesh drops it. No filter is asked and no recovery is scheduled.
- **Local capacity.** `max_concurrent` bounds the decisions in flight for
  the entry. An envelope refused only because those slots are full is
  refused retryably, as above. It is not an outage. When a mesh peer's
  envelope is refused this way, live or during catch-up, that peer gets a
  recovery reconnect once a decision slot is free.
- **Latency.** Mesh decisions run in the sending peer's read path. A slow
  filter delays that peer's other frames, by at most the three-second
  decision timeout for each envelope it asks about.
- **Envelopes stored before the binding.** Binding a topic does not
  re-check envelopes already stored on it. They are served and forwarded as
  before. An envelope already stored is not asked about again.

### Recovery by reconnect

When a bound topic's filter is reachable again after an outage, Anvil
reconnects each connected peer eligible for that topic through the ordinary
disconnect path. The outage is the trigger. A topic is owed a recovery only
on evidence that its side-car, or its filter state, was down:

- a decision could not connect to the side-car at all (refused, reset, no
  response);
- its health probe failed, after the topic had refused an envelope
  retryably since the side-car was last reachable;
- the topic was held by a state fault when an envelope was refused (see
  "Restart and damaged state").

A health probe that fails by itself owes nothing. A probe that fails for
good, such as a `health_path` that answers 404, while decisions are
answered causes no reconnect, unless an envelope is refused retryably in
between. Then one envelope that the filter keeps answering with an error
status gives one recovery reconnect per eligible peer at most every 10
minutes, until the health path is fixed. Doctor shows the failing probe.
A real outage still
recovers: envelopes refused during it, a failing probe, then a passing probe
or an answered decision give one recovery reconnect.

One envelope that gets an HTTP error status, or no answer within the
deadline, is refused retryably and marks nothing owed by itself. A filter
that fails with an HTTP 5xx, or times out, while its health probe passes
does not trigger recovery at all, even when the cause is a lost backend
behind the side-car: the probe says the side-car is up. Peers re-send those
envelopes on their own next reconnect. "Reachable again" means the
side-car's health probe passes, or any of its decisions gets a definite
answer, allow or refuse; either also forgets the refusals so far.

The new connection runs the normal connection-time catch-up, exactly as
after this node was offline. Both sides request catch-up on every new
connection, whichever side dialled, and each bound topic gets its full
catch-up again: one request of 50 envelopes and up to five more pages of
100. It can recover envelopes those peers still hold within their TTL,
subject to that limit and the filter's decision. Catch-up answers are not
matched to requests, so a peer that skips a request only delays recovery
to the next reconnect.

- **Rate limit.** A peer gets at most one recovery reconnect every 10
  minutes. Recoveries due in the meantime, for any topic, are combined into
  its next reconnect. A peer that reconnected on its own after the recovery
  was scheduled is left alone.
- **Who redials.** Every outbound mesh dial comes from the seed and
  class-peer redial loops, so those peers come back after a recovery
  reconnect. An inbound peer comes back when its own node redials, the same
  as after this node was offline. A peer that does not redial stays
  disconnected.
- **Disconnect reason.** A recovery reconnect closes each socket of the peer
  with the reason `envelope_filter_recovery`. It shows as the `reason` of the
  peer's disconnect event in the connection log. The docs keep no list of
  disconnect reasons, so it is named here.
- **Cost.** A side-car whose health probe keeps failing and passing after
  refused envelopes, or that keeps dropping connections, can cause a
  reconnect of each eligible peer every 10 minutes. A side-car that stays
  up and only answers some requests with an error status or a timeout
  causes none, and neither does a health probe that fails by itself.
- **Limit.** An envelope that no connected peer still holds may be lost.
  Retry a refused local publish if the envelope must be delivered.

### Restart and damaged state

The side-car state's presence marker, `sidecar-state.json.present`, records
the envelope-bound topic names. It is updated whenever the bindings change,
before the state file is replaced, so a crash at any point leaves it naming
every bound topic. A node that never had an envelope binding keeps an empty
marker.

- If the state file is missing, unreadable or damaged at startup, the
  topics the marker names are held. Their envelopes are refused retryably on
  `POST /data` and on the mesh, and no filter is asked. `anvil doctor`
  reports the state reason and names them under `unavailable_bindings`.
- If the marker itself cannot be read, or is missing although side-car
  state existed, Anvil cannot tell which topics were bound. Every data topic
  is held until the operator repairs the state; the internal topics above
  keep flowing. `anvil doctor` sets `all_data_topics_held`.
- A node that never had an envelope binding is unaffected.
- A held topic is recovered through its side-car once the state loads and
  the side-car is reachable. Envelopes refused while every data topic was
  held owe their topic a recovery too, so once the state is repaired and
  loaded on the running node, the topic's reconnect re-pulls them. The node
  cannot tell which topics were bound, so it records at most 256 such
  topics, the first refused; other topics are re-pulled by later catch-ups.
  A topic that the repaired state no longer binds is not reconnected for; it
  is recovered by later catch-ups.

## Limits and node keys

Each optional entry field above takes effect when the entry is added,
replaced or loaded, is checked against its bounds then, and defaults to the
fixed limit earlier releases used: an entry that sets none behaves, and is
stored, exactly as before. A value outside its bounds refuses the write or the
load.

Three node keys set the event journal's limits. Each applies after a restart,
can be set with `anvil config set`, `PATCH /admin/settings` or `--set` on
install, and takes 0 or an absent key as the default:

| Key | Default | Bounds | Meaning |
| --- | --- | --- | --- |
| `sidecar.events_max` | `1000000` | 1,000–100,000,000 | Most events the journal keeps; the oldest go first. |
| `sidecar.events_retention_days` | `7` | 1–90 | Longest an event is kept. |
| `sidecar.events_queue` | `10000` | 100–100,000 | Events waiting for the journal writer before more are dropped and counted. |

`overlay.advertise_interval_secs` (default 1,800) is bounded to seven days
(604,800). A larger value is used as 604,800 and a negative one as 1,800, each
with a fixed configuration warning, so a node that loaded before still boots
and its settings overlay is kept.

A forward whose client cancels frees its entry slot as soon as the forward
ends, even while the handler is still unwinding. An upstream 205 reaches the
client with no body and `Content-Length: 0`. A signed forward with a body
keeps the client's HTTP/1.1 connection for the next request.

## Error codes

| Code | HTTP status | When returned |
| --- | --- | --- |
| `ERR_MESH_SERVICE_QUERY` | 400 | Invalid service discovery query or a query over 1,024 bytes. |
| `ERR_SIDECAR_AUTH` | 401 | Invalid, stale or replayed control signature, absent scoped grant, failed body verification, retired event authorization, or a scoped call attempting a public side-car route. |
| `ERR_SIDECAR_BAD_PATH` | 400 | Forward target fails the path or signing field checks. |
| `ERR_SIDECAR_BODY_BUSY` | 429 | Scoped body read slots or the node's scoped body buffer budget are full. |
| `ERR_SIDECAR_BODY_TOO_LARGE` | 413 | Request exceeds the applicable forward or control body limit. |
| `ERR_SIDECAR_BUSY` | 503 | All forward slots for the entry or all applicable stream slots are in use. Free fixed-price forwards without payment include `Retry-After: 1`. |
| `ERR_SIDECAR_CLIENT_RATE` | 429 | A client is over the entry's `client_rate_per_min`. Includes `Retry-After: 1`. |
| `ERR_SIDECAR_CONCURRENCY` | 429 | Four event reads for the entry are already active. |
| `ERR_SIDECAR_CONTROL_LISTEN` | Log only | The control address is invalid or the listener could not bind. |
| `ERR_SIDECAR_CURSOR_EXPIRED` | 410 | The cursor is outside retained journal history. |
| `ERR_SIDECAR_FILTER_ENVELOPE_TOO_LARGE` | 413 | A bound topic's envelope is too large for its filter request. Permanent: no `Retry-After`. |
| `ERR_SIDECAR_FILTER_UNAVAILABLE` | 503 | The admission decision or its budget failed, or a bound envelope was refused. Includes `Retry-After: 3`. |
| `ERR_SIDECAR_INVALID_STREAM` | 400 | The stream mode or limits are invalid, or the entry cannot enable WebSocket. |
| `ERR_SIDECAR_JOURNAL` | 503 or log | The event journal is unavailable for a read. A journal fault can also be logged with this code. |
| `ERR_SIDECAR_JOURNAL_OPENING` | 503 | The journal is opening. Includes `Retry-After: 1`. |
| `ERR_SIDECAR_JOURNAL_RESET` | Log only | The journal's LevelDB files could not be read and the journal was set aside and reset. |
| `ERR_SIDECAR_JOURNAL_SKIP` | Log only | Stored event records that did not parse were skipped and counted in `dropped`. The journal was not reset. |
| `ERR_SIDECAR_METHOD_NOT_ALLOWED` | 405 | Method absent from the public entry's list or a method other than GET on the event feed. |
| `ERR_SIDECAR_PAYMENT_UNAVAILABLE` | 503 | The node cannot offer or settle the necessary side-car payment. |
| `ERR_SIDECAR_QUERY` | 400 | Invalid or repeated event query parameter. |
| `ERR_SIDECAR_RATE` | 429 | Scoped request rate exceeds the entry's allowance. |
| `ERR_SIDECAR_REGISTRY_CONFLICT` | 409 | A competing edit changed the registry during a write. Re-read the registry before retrying. |
| `ERR_SIDECAR_REPAIR_PENDING` | 202 | The state rename committed and the daemon will retry durability or migration cleanup. |
| `ERR_SIDECAR_SCOPE` | 403 | No event grant applies or the query asks for a family outside the grant. |
| `ERR_SIDECAR_STATE_DAMAGED` | Diagnostic only | The state did not pass format or integrity checks. |
| `ERR_SIDECAR_STATE_UNREADABLE` | Diagnostic only | The node could not read the state as a private, bounded regular file. |
| `ERR_SIDECAR_STATE_MISSING` | Diagnostic only | Previously initialized state is missing. |
| `ERR_SIDECAR_STATE_MIGRATION` | Diagnostic only | The node could not load legacy state, validate bindings or complete migration. |
| `ERR_SIDECAR_STATE_LOCK` | Diagnostic only | The registry lock could not be acquired safely. |
| `ERR_SIDECAR_STREAM_LIMIT` | 429 | Eight scoped streams for the entry are already open. |
| `ERR_SIDECAR_TIMEOUT` | 504 | Request buffering or the upstream exchange timed out. |
| `ERR_SIDECAR_UNAVAILABLE` | 502 or 503 | 502 for an unavailable secret, failed exchange, invalid quote, unexpected upstream 402 or oversized response. 503 for an unhealthy or retired entry, or unavailable BRC-31 support. |
| `ERR_SIDECAR_WATCH_LIMIT` | 422 | The `watch` scope request would take the entry past its 100 addresses. |
| `ERR_SIDECAR_WATCH_REQUEST` | 400 | The `watch` scope request body is not valid JSON, is empty, holds more than 100 addresses, or holds an address that does not parse. |
| `ERR_SIDECAR_WATCH_UNAVAILABLE` | 503 | The node's address watcher is off. |
| `ERR_SIDECAR_WEBSOCKET` | 400 | A WebSocket upgrade is disabled or the client handshake is invalid. |
| `ERR_SIDECAR_WRITE_REJECTED` | 503 | The write was rejected because registry storage or the persisted registry was unavailable. |

## Security and known limits

Keep both the service and control listener on loopback. The node daemon runs
unprivileged. Protect the registry and secrets with mode `0600`, and treat a
scope or event grant as access to local node data. Side-car secrets, node
private keys, operator credentials, original payment headers and raw upstream
failure details stay off the public interface. The signed receipt carries
payment metadata and the transaction ID. The event feed carries the fields
listed above and omits message and envelope bodies, stored file content and uploader identities. Control listener HTTP
errors use the node's client-address log redaction.

At startup the node reserves the standalone mesh socket and publishes event
subscriptions before accepting mesh traffic. If the control address overlaps
the mesh listener, control keeps retrying while mesh continues to serve.
