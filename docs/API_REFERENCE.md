# API Reference

## Core Endpoints

| Endpoint | Method | Auth | Description |
|----------|--------|------|-------------|
| `/status` | GET | No | Node health: version, public `identity_key`, header tip, sync lag, `headers.difficulty_check`, `headers.checkpoint`, `headers.rules` (see [Header status fields](#header-status-fields)), warnings |
| `/stats` | GET | No | Extended stats: envelopes, peers, recent connections, demand; the same `headers` object as `/status` |
| `/data` | GET | No | Query envelopes by topic (`?since=TIMESTAMP` for incremental; `?pubkey=KEY`, repeatable, keeps only envelopes signed by those keys) |
| `/data/subscribe` | GET | No | SSE stream of new envelopes by topic (real-time push) |
| `/data` | POST | Bearer or x402 | Publish a signed envelope. A BRC-105 payment may use the header or BRC-118 multipart ([large payments](PAYMENTS.md#large-brc-105-payments)). |
| `/data` | DELETE | Bearer | Delete a stored envelope by `topic` + `key` |
| `/broadcast` | POST | Bearer or x402 | Submit BEEF for validation; forwards to ARC if `?arc=true`. Returns derived `status` field. x402 accepted only when node sets a positive broadcast price. A BRC-105 payment may use the header or BRC-118 multipart. |
| `/messages/subscribe` | GET | Session ticket, or operator token in a header | SSE stream of new BRC-33 messages in real time |
| `/mesh/status` | GET | No | Rate-limited health snapshot; up to 1,000 newest topics, `upstream_status`, and peer-exchange state |
| `/mesh/nodes` | GET | No | Rate-limited federation directory; up to 500 nodes with up to 100 topics each |

`GET /status` returns the compressed public node key as `identity_key`. It is
the same value returned as `identity` by `GET /mesh/status`; neither field is a
private key.

Closed-network overlay federation uses the BRC-31-authenticated
`POST /member/requestSyncResponse` and
`POST /member/requestForeignGASPNode` routes. They accept the same request
bodies and limits as their canonical GASP counterparts, but admit only
identities in `[mesh] allowed_peers`. Missing authentication returns 401;
an authenticated identity outside the allowlist returns 403. A named-peer
sync records those refusals as `ERR_GASP_MEMBER_UNAUTHORIZED` or
`ERR_GASP_MEMBER_FORBIDDEN` in operator-only diagnostics. Peer URLs and these
per-peer results are not exposed by public status responses. A named-peer sync
bounds each exchange with a peer to 180 seconds and caps any reply it does not
already cap more tightly at 64 MiB. That holds on the plain request the
BRC-31 client falls back to when a peer's handshake fails, too: it is the same
client path, with the same deadline and the same cap. A very large node on a
slow link can need longer than 180 seconds; the exchange then fails and the next
run continues from the saved cursor.

The public `POST /requestForeignGASPNode` reserves the memory of its reply from
the route guard before it builds the node, from the size stored with the
transaction: when the guard cannot hold it now the answer is `503` (`node busy`,
with `Retry-After`), and a node whose reply would exceed the server's capacity
answers `422` `node response exceeds server capacity`. Nodes with no stored size
are served as before. A node whose reply would be over about 16 MiB answers `422`; that is reachable only on a node that stored a larger one through GASP with `overlay.gasp_max_graph_bytes` raised.

## Discovery Endpoints

| Endpoint | Method | Auth | Description |
|----------|--------|------|-------------|
| `/topics` | GET | No | List all topics with count and metadata |
| `/topics/{topic}` | GET | No | Topic detail: metadata, publisher, price, demand, identity |
| `/identity/{pubkey}` | GET | No | Publisher identity (from `identity:<pubkey>` envelope) |
| `/.well-known/x402` | GET | No | Machine-readable payment menu |
| `/.well-known/x402-info` | GET | No | Protocol spec (JSON or markdown) |
| `/.well-known/identity` | GET | No | Node identity public key |
| `/.well-known/anvil` | GET | No | Node metadata and capabilities |

Both `/.well-known/x402` and `/.well-known/anvil` include an optional top-level
`contact` field from `[node] contact`. When that setting is empty, the field is
omitted. The payment menu lists `POST /relay/q` when the relay is enabled,
has a positive price and a payment gate, and uses open access or listed
access with at least one allowed identity. Priced storage listings follow
the same access rule.

## Certificate-gated paid routes (v3.10.2)

An operator can require a current [certgate](#messaging-endpoints-brc-33)
admission on the node's own paid routes. The key is off by default:

```toml
[certgate]
certifiers = ["<compressed certifier key>"]
types = ["<Base64 certificate type ID>"]

[certgate.payments]
paths = ["/tx/{txid}/beef", "/broadcast"]
```

`paths` uses the same path keys as `[api] endpoint_prices`: a path from the
paid-route catalog that `/.well-known/x402` lists (a templated path such as
`/tx/{txid}/beef` gates every request it matches), or a concrete path one of
the catalog's templated paths matches. Free catalog routes are not paid routes.
The node refuses to load a path outside the catalog, a repeated path, or a
non-empty list without `[certgate]` certifiers and types, with a fixed message
that names the path.

**Setting `paths` makes the node certificate-only for BRC-31.** Once any path
is gated, the node's one shared BRC-31 handshake asks **every** BRC-31 client
of the node for the `[certgate]` certificate set, as it already does when
certgate guards messaging senders, gateway registration, or private homes.
The BRC-31 session stays unauthenticated until a matching certificate
arrives, so every BRC-31 route on the node requires the certificate set at
the handshake, not only the gated paid routes:

- A canonical client (`AuthFetch`) whose wallet holds a matching certificate
  answers automatically and is served on every route. Its wallet may ask its
  user to reveal the requested fields even when the client only uses ungated
  routes.
- A BRC-31 client without a matching certificate can't use any BRC-31 route
  on that node, whether it never answers the certificate request or answers
  it with no certificates. Each request waits out the certificate wait,
  `api.brc31_certificate_wait` (default `10s`), and gets
  `408 CERTIFICATE_TIMEOUT`.
- Plain HTTP routes, which use no BRC-31, are unaffected, and so is x402
  payment without BRC-31.

`anvil doctor`, the boot log and the operator configuration warnings carry
one fixed line saying so whenever `paths` is set.

A request on a gated path is handled in this order:

1. BRC-31 authentication. A caller without a BRC-31 identity gets
   `401 ERR_BRC31_REQUIRED`, the refusal every other BRC-31-required route
   gives, whatever payment headers it sends. On a gated `/broadcast` that
   holds at any price, `0` included, whether or not an operator token is
   configured.
2. Certificate admission, before any payment step and before any free way
   into the handler. A node operator, by the operator token or by an operator
   BRC-31 identity (`[admin]` operator keys), skips this step on every gated
   route, as on storage; so does an operator-granted side-car scoped call.
   On a gated `/broadcast` the free tip update of a tracked origin is offered
   only after this step, so it needs a current admission like a paid
   broadcast.
3. The payment challenge and settlement.
4. The handler.

Three existing rules keep their place around that order:

- **Stored results replay first.** On the routes that replay the original
  result for an identical settled payment (storage `/upload` and `/renew`,
  any payment method), that stored result is returned before the
  certificate step. Nothing is served or settled again: it is the answer the
  payment already bought.
- **A started attempt may finish.** A payment on a multipart-capable route
  the certificate step gates by path (storage `POST /upload` and
  `POST /renew`, `POST /broadcast`, `POST /data`, `/relay/q` and
  `POST /q/{id}`; side-cars are priced by their entry and take no such
  exception) that the node recorded while its payer
  was admitted, whose attempt did not complete (for example its insertion
  was interrupted), may complete after a revocation: that
  completion is the one attempt the payment bought. It applies only to a
  priced request that the payment step itself would take as that attempt's
  retry: the same request binding, a recovery record that has not expired,
  the same authenticated payer, and the payment's prefix held as used by the
  same transaction. Any other retry, a legacy record with no request binding,
  or a request the node now quotes at `0` gets the certificate refusal.
- **Existing gates keep their order.** The messaging sender policy
  (`[messaging] require_sender_certificate`, `403 ERR_RELAY_NOT_ADMITTED` on
  `/relay/q`) and the app-token gate of a token-model topic on `GET`/`HEAD`
  `/data` and `/data/subscribe` answer before the paid-route decision, as
  they did before. Both refuse before any payment step.

The gate matches a request on the same raw (escaped) path the node's router
uses, so every request a gated pattern serves is gated. Storage and the owner
relay make the admission decision once per request.

A refused request is never sent a `402` and never settles a payment. The
refusals are:

| Status | Code | Meaning |
|--------|------|---------|
| 403 | `ERR_CERTIFICATE_REQUIRED` | The identity has no current admission. The body carries `requestedCertificates`: the BRC-103 requested set (`certifiers`, `types` -> fields). |
| 403 | `ERR_CERTIFICATE_REVOKED` | The identity's certificate was refused or removed because its revocation outpoint was spent. |
| 503 | `ERR_CERTIFICATE_CHECK_UNAVAILABLE` | The revocation check could not be made (strict mode). `Retry-After: 30`: after a failed check, or one whose caller gave up before the provider answered, the node asks the revocation provider about that certificate at most once per 30 seconds, with at most one check in flight, whichever path asks (a fresh presentation at the handshake, a paid request, or a recheck of a cached admission; a private-home claim restored at boot shares a check in flight but is not deferred), and answers every request in between with this refusal (it fails closed). |

A certificate the gate refuses during the handshake fails that handshake for
a canonical client, as on a messaging-guarded node; the codes above answer a
request on a session that is authenticated without a current admission, such
as one whose certificate was revoked mid-session. A revocation refuses the
next request. A request that had already settled is served, because a payment
buys one attempt. On storage `/upload` and `/renew`, which replay the original
result for an identical settled payment, the replay comes before the
certificate step: a payer who paid while admitted and retries the identical
payment after a revocation gets the original result, or the recorded attempt
its payment bought. A new, unpaid request gets `403 ERR_CERTIFICATE_REVOKED`.

A recorded refusal stands for 15 minutes and is then derived again: an
unchecked certificate is dropped, so the node asks for it again
(`ERR_CERTIFICATE_REQUIRED`), and a revoked one stays revoked while its
revocation outpoint is in the revocation record below. A revocation never
turns back into an admission.

Revocation is recorded per revocation outpoint, for every identity (BRC-52: a
spent `revocationOutpoint` means revoked). A spend the spend watcher reports,
once verified by executing the spend against the output, refuses the next
request at once, without waiting for the one-hour recheck: every admission,
private-home claim pin and gateway registration on that outpoint is removed,
whichever identity holds it. The same holds for a spend found by a fresh
presentation, a recheck or a boot-time restore. The recorded revocation comes
before any cached admission. A revocation is final while the node runs: a
revoked outpoint is refused from the record (`403 ERR_CERTIFICATE_REVOKED`)
with no revocation provider check, on every path, and no later answer clears
it, neither the provider's nor a cached one. A revocation that a reorg undoes
takes effect after the next restart. The record holds 10,000 outpoints. Past
that, the one recorded longest ago is dropped, and a check that started
before the drop admits nothing.

A private-home claim keeps its pinned admission
through a revocation check that can't be made, but the pin does not make a
paid request current: in `strict` mode that request gets
`503 ERR_CERTIFICATE_CHECK_UNAVAILABLE` until the check can be made. Canonical clients present certificates only at the
handshake, so a client refused mid-session (`ERR_CERTIFICATE_REQUIRED` or
`ERR_CERTIFICATE_REVOKED`) that holds a current certificate opens a new
BRC-31 session to present it.

Gating applies to the path, whoever is paid on it. Gating `/data`, for
example, gates every payer of `/data`, including the readers of other apps'
topics that pay those apps.

`/.well-known/x402` marks each gated catalog entry with
`"certificate_required": true`; the field is absent otherwise. A concrete
gated path is not a catalog entry and is not marked. Revealed field values
stay in certgate's bounded admission cache: they are never logged and never
appear in a public answer. The operator doctor row `certgate.payments` always
carries the fixed detail that the node is certificate-only for BRC-31, the
gated path count, the admission counters, and `ready`. `ready` is false, and
the row fails, when the gate can't admit anyone (no gate or no node wallet),
when the spend watcher can't revoke (`spend_watcher` false: no spend verifier,
or the latest watch registration failed), or when `revocation_check` is
`strict` and the latest revocation check found no provider answering
(`revocation_provider` false). `anvil doctor` also lists the gated paths from
the local configuration.

## Messaging Endpoints (BRC-33)

Point-to-point messaging between compressed secp256k1 identities. BRC-31
mutual authentication is preferred and scopes callers to their own identity;
the operator token remains a broad, node-scoped fallback. A BRC-31 message
that fails authentication for a reason the node does not name (a forged or
unknown nonce, an unsupported auth version, a bad signature) is answered with
the fixed `401 ERR_AUTH_FAILED`, without an `x-bsv-auth-version` header and
without the underlying error text.

Certificate admission is optional. `[messaging] require_sender_certificate`
gates message sends, `[gateway] allow_registration` mounts the gateway
registration routes described below, and private-home writes use the same gate.
Enabling any of those uses makes the node ask
every BRC-31 client for a certificate during the one shared handshake for this
host. A non-empty
[`[certgate.payments] paths`](#certificate-gated-paid-routes-v3102) does the
same, and then every BRC-31 route on the node requires the certificate set.
The request applies to `/sendMessage`, `/listMessages`,
`/acknowledgeMessage`, `/messages/session`, `/messages/home`, and the two registration endpoints.
A client that does not present an accepted certificate is not BRC-31
authenticated on that node, so it cannot use any of those routes as an identity
or mint a ticket for `/messages/subscribe`. The operator-token fallbacks remain
available where the endpoint table says so. An authenticated sender without a
current admission receives `403 ERR_SENDER_CERTIFICATE_REQUIRED` from
`/sendMessage`.

TypeScript `@bsv/sdk` clients can present certificates during this handshake.
Go SDK v1.7.9 accepts an empty HTTP reply for every non-initial handshake
message; v1.7.8 treats an empty reply as an error. Both versions send no
matching certificate when the requested field list is empty. Use `@bsv/sdk` clients
with a node that has either switch on.

`[certgate]` supplies the accepted compressed certifier keys and Base64
certificate type IDs, per-type revealed fields, whether an unrevocable type is
allowed, and the revocation policy. The default policy is `strict` with a
one-hour recheck. Revocable certificates are watched by their revocation
outpoint; a verified spend of it refuses the next request and removes every
admission on that outpoint and any gateway registrations owned by those
identities, without waiting for the recheck. That revocation is final while
the node runs: the outpoint is refused from a record of 10,000 outpoints with
no provider check, and a revocation a reorg undoes takes effect after a
restart. An admission backing a live private-home claim is pinned until
that claim is released, revoked, expired, or rebound. If private homes and
certgate are both enabled, `private_home_max_members` cannot exceed the 10,000
outpoint spend-watch cap.

| Endpoint | Method | Auth | Description |
|----------|--------|------|-------------|
| `/sendMessage` | POST | BRC-31 or operator token | Send a message to a recipient by pubkey |
| `/listMessages` | POST | BRC-31 or operator token | Retrieve messages for a recipient's message box |
| `/acknowledgeMessage` | POST | BRC-31 or operator token | Delete messages after receipt |
| `/permissions/quote` | GET | BRC-31 or operator token | Delivery quote for one or more recipients; every fee is 0 on this node |
| `/messages/session` | POST | BRC-31 | Mint a five-minute, identity-scoped SSE token |
| `/messages/subscribe` | GET | Session ticket or operator header | Stream newly arrived messages for one message box |
| `/messages/home` | POST | BRC-31 only | Create, renew, move, or release the caller's private homes |
| `/messages/home` | GET | BRC-31 only | Read the caller's own current private-home claim |

### Gateway registration endpoints

When `[gateway] enabled = true` and `allow_registration = true`, the shared
BRC-31 surface also mounts `POST /gateway/sites` with `{"domain":"name"}` and
`DELETE /gateway/sites/{domain}`. Both require a current certificate admission.
Registrations are stored in `<data_dir>/gateway-registrations.conf`; the daemon
never edits the operator `sites_file`. The live gateway allowlist merges both
files, but the domain's `_ordfs` TXT record still determines the origin that is
served.

An identity may own 10 registrations, with 1,000 total. A caller can delete
only its own registrations. Domains in the operator file cannot be registered
or deleted through these endpoints and return HTTP 409 with
`ERR_OPERATOR_DOMAIN`. Certificate revocation removes only that identity's
registrations. `anvil gateway sites list` marks registered entries, and
`anvil gateway sites remove <domain>` can remove either kind. The singular
`site` command remains accepted for compatibility.

### Gateway site pins

An operator may hold an explicit gateway site at a tracked sequence or
outpoint with `PUT /admin/sites/{entry}/pin`, supplying exactly one of
`{"seq":N}` or `{"outpoint":"TXID_VOUT"}`. `DELETE /admin/sites/{entry}/pin`
clears that local selector without removing the site. Both routes are
operator-only and update the data-directory sites overlay. `GET /admin/sites`
includes `pin`, `resolved_outpoint`, `resolution_status`, and `source` for each
entry. A pin that cannot be proven in the tracked history returns 503 when the
site is served; the gateway never substitutes the latest version. DNS TXT
records only discover origins and cannot set a pin.

| Route | Method | Body |
|---|---|---|
| `/admin/sites/{entry}/scope` | GET | Empty |
| `/admin/sites/{entry}/scope-limits` | PUT | One or more of `max_depth`, `max_outpoints`, and `max_bytes` |
| `/admin/sites/{entry}/scope-limits` | DELETE | Empty |

`GET /admin/sites/{entry}/scope` reports the same resolved origin, effective
latest version, pin, and scope limits that site serving uses. It is
operator-only. The response pages only `scope.outpoints`, in sorted order;
`?limit=N` defaults to 1000 and accepts 1 through 10000, and
`?after=TXID_VOUT` resumes strictly after that outpoint. `scope.total` is the
complete count and `scope.next` is empty on the final page. Versions are
oldest first and are not paged. `site_map` says whether the effective latest
version is a site map (`ord-fs/json`), whether it is valid, how many entries it
has, and a fixed reason when it is invalid. When the latest version cannot be
fetched, `present` is false and `error` is `fetch failed`.

```json
{"entry":"…","kind":"domain|origin","origin":"TXID_VOUT","latest":"TXID_VOUT","pinned":false,"versions":["TXID_VOUT"],"scope":{"state":"complete|incomplete","truncated_by":[],"total":1,"bytes_fetched":0,"outpoints":["TXID_VOUT"],"next":""},"limits":{"max_depth":4,"max_outpoints":2000,"max_bytes":33554432,"source":"node|site"},"site_map":{"present":false,"valid":false,"entries":0,"error":""}}
```

The route returns `gateway_off` (404) when gateway mode is disabled,
`site_unknown` (404) for an unconfigured entry, and `site_unresolved` (502)
when a configured domain has no current `_ordfs` resolution. A scan already in
progress waits up to 20 seconds, then returns `scope_scanning` (503) with
`Retry-After: 5`; retrying joins the same scan. Invalid page values return 400.

Per-site scope limits are stored separately from the sites files. Fields left
out of a PUT inherit the node-wide gateway value, and deleting the override
restores all node-wide values immediately. A cached scope that reaches a walk
bound remains usable and deterministic, but is reported as `truncated` by
gateway statistics and the doctor check so the affected origin and limit are
visible.

### POST /sendMessage

```json
{
  "recipient": "02abc...def",
  "messageBox": "inbox",
  "body": "hello"
}
```

Response: `{"status":"success","messageId":"7f..."}`

`messageId` is an opaque string. Newly generated IDs are 64 lowercase hex
characters, while messages received from older nodes can retain legacy IDs.
Never parse, sort, increment, or otherwise treat a message ID as a number.

#### The canonical nested body (several recipients, client-chosen IDs)

`/sendMessage` also takes the body the canonical `message-box-server` and its
stock client (`@bsv/message-box-client`) send. Both bodies work on the same
route. A body with a `message` member is the nested form (a `null` one returns
`ERR_MESSAGE_REQUIRED`); anything else is the flat form above, whose request
and response are unchanged.

```json
{
  "message": {
    "recipients": ["02abc...def", "03123...456"],
    "messageBox": "inbox",
    "messageId": ["id-for-first", "id-for-second"],
    "body": "hello"
  }
}
```

- `recipients` is an array, or `recipient` is a string or an array. Each is a
  compressed secp256k1 key in hex. Between 1 and 100 are allowed; 0 or 101
  returns `ERR_TOO_MANY_RECIPIENTS`. Naming the same recipient twice returns
  `ERR_DUPLICATE_MESSAGE`.
- `messageId` is required: one per recipient, in the same order (a lone string
  is allowed for one recipient). Each is 1 to 256 bytes of printable ASCII
  (`0x21` to `0x7e`); the printable rule is stricter than the canonical server,
  so that a copy can cross the mesh.
- `messageBox` and `body` follow the validation below. `messageBox` is trimmed.
- The ID a client chooses is the stored ID, so `listMessages` returns it and
  `acknowledgeMessage` takes it. An inbox slot is the recipient, the node the
  message entered the mesh through, the sender and the ID. Two messages that
  differ in any of those can share an ID in one inbox, and acknowledging an ID
  acknowledges every message in the caller's box that holds it. One sender
  cannot block another's ID, and a node cannot squat an ID by forwarding it.
- Sending a slot the inbox already holds with a different message returns 400
  `ERR_DUPLICATE_MESSAGE`. Sending it again unchanged (same box and body)
  while it is still held counts as delivered: the answer is a success and no
  second copy is stored, so a client can retry a whole batch. After the
  recipient acknowledges, sending the same ID again is a fresh message and is
  accepted, as the canonical server accepts it after its delete-on-ack. An
  acknowledgement keeps only a tombstone that drops a replay of the
  acknowledged copy (the same signed timestamp) arriving later by forward.
  A recipient's private homes share an acknowledgement as that same per-copy
  entry (ID, origin, sender, signed timestamp), so a current home deletes only
  that copy at that timestamp or earlier. If the acknowledging home holds no
  copy, it sends an up-to entry (ID and acknowledgement time); the receiving
  home deletes copies signed at or before that time, and the acknowledging
  home drops a later-arriving copy signed at or before it the same way.
  Received up-to times are capped at the receiver's current time and cannot
  move an existing up-to tombstone backwards. The time has one-second
  precision and comes from the acknowledging home's clock: a resend signed in
  the same second, or by an origin whose clock is behind, is covered too, and
  an acknowledged copy signed by an origin whose clock is ahead is not. An
  acknowledgement names only IDs, so an up-to entry covers that ID's copies
  from every sender and origin; two senders that choose the same ID for one
  recipient share it.
  An older home (home protocol version 1) sends a bare ID instead; it deletes
  the copies held when it arrives, except when this home holds any live
  acknowledgement tombstone of that ID, including one left by a local
  acknowledgement of another sender's copy: the bare entry is then taken as a
  replay and deletes nothing (so an older home's acknowledgement of a later
  resend of that ID is not applied here either: the resend shows again until
  the recipient acknowledges it at this home or its tombstones expire). When
  this home holds no live tombstone of the ID, each replay of a version-1
  home's bare ID deletes the copies held then, including a fresh resend of the
  ID accepted here since (for example when the first copy reached only the
  older home, so its bare ID deleted nothing here and left no tombstone, or
  when this home's window is shorter than the older home's): upgrade all of a
  recipient's homes before relying on acknowledgement sync to keep resends. A
  current home sends no acknowledgement entry to a version-1 home, and sends
  a co-home whose version it has not learned yet nothing until that home's
  status arrives, when the catch-up sends the stored acknowledgements if its
  version applies them.
- An acknowledgement made at the recipient's home does not reach the sender's
  node when that node holds only a relay copy (the recipient is Elsewhere or
  Unadvertised there). A resend of the same ID with new content (for example a
  re-encrypted body), signed in a later second than the held copy, replaces
  that relay copy and is forwarded. At the recipient's home a resend with new
  content of a message it still holds is `ERR_DUPLICATE_MESSAGE`, as at the
  canonical server. A middle node that holds a relay copy of a slot likewise
  stores and relays a copy of that slot signed later, and drops an older or
  equal one.
- Known limit: a custom client that reuses an ID for a new body gets the relay
  to replace its unread copy, and a home that still holds the original drops
  the resend without an error (the sender saw success at the relay). Stock
  clients derive the ID from the plaintext, so a new message has a new ID; a
  resend of the same message keeps the ID with a re-encrypted body.
- Known limit: an identical-body resend after the recipient acknowledged the
  first copy at its home is lost when the relay kept the original body: the
  relay forwards the held copy with its old signed time, and the home holds
  the acknowledgement of that copy and drops it. A re-encrypted body is not
  affected; that holds for a single send, while a batch send shares one body
  and so is affected.
- Known limit: for the same reason, an identical-body resend while the
  sender's node still holds the first copy goes out with that copy's signed
  time, so a node whose own window (its max(`ttl_seconds`, 3600), below) is
  shorter than the copy's age drops it as stale. A home with a shorter window
  that was unreachable when the first copy went out does not get it from such
  a resend (earlier releases stored it). The node does not give the resend a
  new time: a retried batch stays the same message, and a new time would make a
  retry after the recipient's acknowledgement look like a fresh send, so the
  acknowledged message would show again; a forward carries no other field a
  receiver could tell the two apart by. These limits apply to every
  identical-body resend, which includes the stock client's multi-recipient batch
  send (one shared plaintext body, with an ID derived from the plaintext, so a
  retried batch repeats each recipient's body and ID) and any send made with
  `skipEncryption`. A stock client is affected too: after a long
  outage a batch retry to a home with a shorter window can be dropped there while
  the client saw `200`. A re-encrypted resend (a single send the client encrypts
  again) gets a new time and reaches that home, and so does an identical resend
  once the held copy has expired (`forward_copy_ttl`) and been swept.
- The same applies to a relay: a node with a shorter window that is the only path
  to a home with a longer window drops the resend's old-signed forward as stale,
  and the home does not get it.
- A forwarded copy signed more than max(`ttl_seconds`, 3600) seconds ago (the
  acknowledgement window; a copy exactly that old is still accepted) is
  dropped, on every row, and counted in the operator-only
  `messages_forward_stale`: an acknowledgement tombstone lives the same
  window (through its last second), so an older copy cannot be told from a
  replay of an acknowledged one. A forward with a signed time of 0 is older
  than the window and is dropped. A small `ttl_seconds` does not shorten the
  window. The other side of that: under a `ttl_seconds` below 3600, a message
  that expired at its home unacknowledged can come back there through a
  replayed forward for up to 3600 - `ttl_seconds` seconds after it expired.
  That window is not the only way a message comes back. Tombstones are capped
  at 10,000 per recipient and 1,000,000 per node, and the oldest is evicted
  first, so a replayed forward of a copy whose tombstone was evicted is
  delivered again while it is inside the window. A co-home with a larger
  `ttl_seconds` that was unreachable for longer than this home's window never
  gets the acknowledgement (acknowledgement pages are sent only while their
  tombstones live), and on reconnect hands its copy back here through the
  home-copy path for a full `ttl_seconds`. That path has no age gate, so
  co-homes can also hand an expired, unacknowledged copy back to each other,
  each time with a fresh `ttl_seconds`.
- A forwarded copy keeps the ID. A copy that arrives by forward and is already
  held is dropped without an error. An ID of exactly 64 lowercase hex
  characters chosen by a client crosses the mesh only to nodes that carry this
  release; see Rollout below.
- Each recipient's copy takes the same home-aware path a flat send takes: a
  Home recipient is stored and not forwarded, others are stored and forwarded
  as the node's messaging policy sets.

Response:

```json
{"status":"success","message":"Your message has been sent to 2 recipient(s).",
 "results":[{"recipient":"02abc...def","messageId":"id-for-first"},
            {"recipient":"03123...456","messageId":"id-for-second"}]}
```

A batch is all or none. Every check runs before anything is stored: shape,
IDs, keys, a slot that would hold a different message, each recipient's
quota, and a forward target for each copy this node does not keep. The stored
copies then reach disk in one write, and forwards go out after that commit. A
refusal therefore stores nothing and sends nothing, and the same batch can be
sent again once the cause is gone. The one error that can follow the commit is
503 `ERR_MESSAGE_UNDELIVERED` for a copy kept only by forwarding that found no
peer in the moment after the check; sending the batch again finishes it (the
stored copies read as delivered).

Copies are limited per client address (a flat send is one copy): one token per
copy, 30 a second with a burst of 100, answered with 429 `ERR_RATE_LIMITED`
before anything is stored.
This is in addition to the per-request limit.

Messaging on this node is free. A nested `payment` (the stock client sends one
with no outputs) is accepted and ignored: it is never read, internalized or
broadcast, which is what the canonical server does when every fee is 0.

##### Divergences from the canonical server

- A shared ID across senders or origin nodes is stored as separate messages
  (the canonical server keeps a `messageId` unique server-wide).
- An identical resend that is still held is a success; the canonical server
  answers a duplicate.
- A resend with new content replaces a relay copy (a node that is not the
  recipient's home); the canonical server, which is always the recipient's
  server, answers a duplicate while it holds the message.
- The same recipient twice in one batch is refused with
  `ERR_DUPLICATE_MESSAGE` (the canonical server answers its own
  duplicate-recipient code).
- `payment` is ignored, not charged or internalized.
- A message ID must be printable ASCII (`0x21` to `0x7e`), 1 to 256 bytes.
- `acknowledgeMessage` of an unknown ID is a 200 with `"acknowledged":0`.
- A forwarded fresh resend that carries the same signed second as the
  acknowledged message cannot be told from a replay and is dropped.

##### Rollout

A node older than this release drops a forwarded client-chosen ID of 64
lowercase hex characters, because its binding check reads that form as a
node-derived ID. For a stock-client message to cross the mesh, both the
sender's node and the recipient's home must run this release.

While a recipient's homes run different versions, a home on v3.9.0 or older
(home protocol version 1) does not understand the structured per-copy or up-to
entries, and a bare ID would delete any sender's copy of that ID there and
refuse a later send of it. A current home therefore sends it no acknowledgement
entries at all, live or on reconnect: a message acknowledged at another home
stays visible at the older home until it expires. Upgrade the older home. Its
own bare-ID acknowledgements still reach the current homes, which apply them
as described above.

Nested-body error codes: `ERR_MESSAGE_REQUIRED` (`message` is not an object),
`ERR_RECIPIENT_REQUIRED`, `ERR_TOO_MANY_RECIPIENTS`,
`ERR_INVALID_RECIPIENT_KEY`, `ERR_MESSAGEID_REQUIRED`,
`ERR_MESSAGEID_COUNT_MISMATCH`, `ERR_INVALID_MESSAGEID`,
`ERR_DUPLICATE_MESSAGE`, `ERR_MESSAGE_UNDELIVERED`, plus the box, body and
quota codes in the table below.

### GET /permissions/quote

`GET /permissions/quote?recipient=KEY&messageBox=BOX`, with `recipient`
repeated for several (at most 100). It sits behind the same BRC-31 auth and
CORS as `/sendMessage`, so the reply carries the `x-bsv-auth-identity-key`
header, which the stock client reads as the delivery agent's key. Every fee is
0, no recipient is blocked, and the node holds no per-recipient permissions.

One recipient:
`{"status":"success","description":"...","quote":{"deliveryFee":0,"recipientFee":0}}`

Several recipients: `{"status":"success","description":"...",
"quotesByRecipient":[{"recipient","messageBox","deliveryFee":0,"recipientFee":0,
"status":"always_allow"}],"blockedRecipients":[],
"totals":{"deliveryFees":0,"recipientFees":0,"totalForPayableRecipients":0}}`

Errors: `ERR_MISSING_PARAMETERS`, `ERR_INVALID_MESSAGE_BOX`,
`ERR_TOO_MANY_RECIPIENTS`, `ERR_INVALID_PUBLIC_KEY` (names the bad indexes).

The sender is the BRC-31-authenticated caller identity, or the node identity
when the operator-token fallback is used. Messages are forwarded across the
mesh via gossip. Each forward is signed by its origin node, which attests the
sender it authenticated (legacy forwards are signed by the sender), and is
verified before delivery. A mesh forward's non-empty
`OriginNode` must be a 66-character compressed secp256k1 public key. Unacknowledged
messages expire after 7 days.

### POST /listMessages

```json
{
  "recipient": "02abc...def",
  "messageBox": "inbox"
}
```

Response:

```json
{
  "status": "success",
  "messages": [{
    "messageId": "7f...",
    "sender": "02xyz...",
    "recipient": "02abc...def",
    "messageBox": "inbox",
    "body": "hello",
    "timestamp": 1712345678,
    "senderAttestedBy": "local",
    "toll": {
      "txid": "ab...", "vout": 1, "satoshis": 25,
      "derivationPrefix": "cHJlZml4", "derivationSuffix": "c3VmZml4",
      "senderIdentityKey": "0279be66...1798"
    }
  }]
}
```

`toll` is optional. Only the node sets it, on a message a paid queue
delivered after a toll payment; a client cannot send it. See
`docs/operator/claim-pools.md`.

Entries are returned in local arrival order. `senderAttestedBy` is one of
`"local"` (created by this node), an origin node's compressed public key (that
node attested the claimed sender after authenticating the submission),
`"sender"` (only this value means a legacy sender-signed forward), or
`"unknown"` (migrated legacy record). An origin-node attestation is not an
end-to-end sender signature. An empty box returns `"messages":[]`.

A positive `limit` is capped at 100. When `limit` is omitted, `null`, or zero,
one call returns at most 10,000 messages. Treating zero as omitted is a deliberate
back-compat divergence: the canonical server rejects zero. Every call, with or without `limit`,
returns at most 32 MiB of total body bytes, so a page can hold fewer messages
than `limit` (at least one message is returned when the box is non-empty).
Acknowledge the returned IDs and list again to drain any remainder.

For BRC-31 callers the recipient is always the caller's identity. With the
operator token, an omitted recipient defaults to the node identity. On a node
without an identity key, operator-token list and acknowledge requests must name
the recipient explicitly; otherwise they return `400 ERR_INVALID_RECIPIENT_KEY`.

### POST /acknowledgeMessage

```json
{
  "recipient": "02abc...def",
  "messageIds": ["42", "43"]
}
```

Response: `{"status": "success", "acknowledged": 2}`

Each ID must be 1–256 bytes and not whitespace-only. Duplicate IDs are
acknowledged once. An ID acknowledges every message in the caller's box that
holds it. If none of the valid IDs match stored messages, the
idempotent response remains HTTP 200 with `"acknowledged":0` (an intentional
divergence from the canonical server).

### GET and POST /messages/home

These routes exist on an open mesh when `[messaging] backup_homes = true` (the
default), or on a closed mesh when `[messaging] private_homes = true`. Home sets
are an Anvil extension modeled on BRC-34/PHIP, not canonical BRC-33. POST accepts
`{"claim": RECORD}` with a maximum 16 KiB body. It requires BRC-31 mutual
authentication as the same identity named by `record.member`; the operator
token is never accepted. GET returns only that authenticated caller's current
claim and never accepts a recipient override. In the route classification,
`/messages/home`, `GET /messages/home`, and `POST /messages/home` are all
identity-authenticated, messagebox-rate-limited, bounded-body routes, like the
other BRC-31 messagebox endpoints.

A claim response includes
`{"status":"success","homes":[...],"expiresAt":N,"recordRoute":{"mode":"named_homes","closedToPublic":false,"withheldHomes":[]}}`.
On a closed mesh, `closedToPublic` is true and `withheldHomes` names any
public-class home that will not receive the record or copies. A release response is
`{"status":"success","released":true}`. GET returns
`{"status":"success","claim":RECORD,"homeStatus":{"CO_HOME":"connected|waiting"}}`
or `404 ERR_NO_CLAIM`. `homeStatus` lists only the owner's other named homes;
`connected` means an admitted socket is ready, while `waiting` means that home is
not connected now. When certgate
is configured, POST also requires a current admission and otherwise returns
`403 ERR_CERTIFICATE_REQUIRED`. If its revocation watch cannot be retained,
POST stores no claim and returns `503 ERR_CERTIFICATE_WATCH_UNAVAILABLE`. A connected named gateway that has not
negotiated private-home support causes `409 ERR_HOME_INCOMPATIBLE`; disconnected
homes are checked on reconnect and are not selected until they acknowledge the
claim version.

The owner signs one complete set of one to three node identity keys. On an open
mesh the signed record, messages, acknowledgements, queue/feed setup, and
reconnect catch-up go only to those named homes; they are never broadcast to a
third node. A sender tries one home URL and moves to the next advertised URL on
failure; the relay needs no special failover mode. Homes copy accepted
message-box and queue messages with the same message ID, and an acknowledgement
at any home clears the others. Feed posts keep the same post ID, and deleting a
post at one home clears it at the others. Queue and feed setup uses monotonic
versions so stale reconnect data cannot undo a rotation, revocation, member
change, or delete. Setup copies contain secret hashes, never plaintext secrets,
and do not copy operator suspension. Copies and catch-up consume each home's
normal owner, sender, inbox, feed, and node quotas.

`backup_homes` defaults to `true`; `backup_home_peers` defaults to 32 and accepts
1–1024 simultaneous on-demand co-home connections. Ordinary admitted mesh
connections do not consume a slot. Owed co-homes rotate fairly through busy
slots, and a claim is never rejected merely because all slots are occupied.
`backup_home_new_owners_per_hour` defaults to 20 and accepts 1–10,000. It limits
new owner identities per client address in a rolling hour; an over-limit request
gets `429 ERR_BACKUP_HOME_NEW_OWNER_LIMIT` with `Retry-After`, while an existing
owner may still renew, move, or release a claim. This allowance applies only on
an open mesh; a closed mesh relies on its peer admission policy.
`private_homes` keeps its closed-mesh meaning and
requires a non-empty `[mesh] allowed_peers`. The other defaults are
`private_home_max_members = 10000` (valid range 1–1,000,000, or at most 10,000
when certgate is configured) and
`private_home_max_ttl = 2592000` seconds (valid range 3,600–7,776,000). Claims,
releases, revocations, acknowledgements, and capability status travel only over
an allowed identity's retained, admitted primary mesh socket. Pending or
unbound sockets, duplicate losers, and rejected sockets cannot dispatch these
frames. Peer exchange may discover an allowed identity's address, but its
heartbeat and candidate state never contain home records and do not
bypass admission, capability negotiation, or per-claim acknowledgement. A
relay-only send with no ready target returns `503 ERR_MESSAGE_UNDELIVERED`.
Trusted revocation cutoffs are stored separately from live claims and are
accepted even when the live registry is full. The cutoff store has the same
configured member cap; while it is full, new claims are refused fail closed.
Regardless of the signed set, a message or record whose provenance entered
through a closed mesh is never copied to a public-class node.

### Message validation, quotas, and errors

- `recipient` must be a valid 33-byte compressed secp256k1 public key encoded
  as 66 hex characters.
- `messageBox` is required and is 1–128 bytes; bytes below `0x20` and byte
  `0x7f` are rejected. Message bodies are required and are limited to 1 MiB.
- An acknowledgement accepts at most 1,000 message ID strings, each 1–256
  bytes. A list `limit` must be a non-negative integer and is capped at 100.
- Per sender/recipient storage defaults to 1,000 messages and 64 MiB. The
  node-wide defaults are 1,000,000 messages and 2 GiB. Per-inbox limits default
  to 5,000 messages and 64 MiB across all boxes for a recipient. Set either
  limit to `0` to disable that dimension. An inbox already over a cap keeps
  its messages and refuses new sends with HTTP 429 `ERR_INBOX_QUOTA_EXCEEDED`
  until acknowledgement or expiry frees enough room.

Validation, quota, rate-limit, and internal failures use this shape:

```json
{"status":"error","code":"ERR_...","description":"...","error":"..."}
```

Malformed JSON request bodies and authentication failures retain the simpler
`{"error":"..."}` shape.

| HTTP | Code | Meaning |
|------|------|---------|
| 400 | `ERR_INVALID_RECIPIENT_KEY` | Recipient is not a compressed secp256k1 key |
| 400 | `ERR_INVALID_MESSAGEBOX` | Message box is empty or contains a forbidden control byte |
| 400 | `ERR_MESSAGEBOX_TOO_LARGE` | Message box exceeds 128 bytes |
| 400 | `ERR_INVALID_MESSAGE_BODY` | Message body is invalid or missing |
| 413 | `ERR_MESSAGE_BODY_TOO_LARGE` | Message body exceeds 1,048,576 bytes |
| 400 | `ERR_INVALID_LIMIT` | `limit` is not a non-negative integer |
| 400 | `ERR_MESSAGE_ID_REQUIRED` | `messageIds` is missing, null, or an empty array |
| 400 | `ERR_INVALID_MESSAGE_ID` | `messageIds` has the wrong type, or an ID is empty, whitespace-only, or exceeds 256 bytes |
| 400 | `ERR_DUPLICATE_MESSAGE` | The slot (recipient, origin node, sender, `messageId`) already holds a different message |
| 503 | `ERR_MESSAGE_UNDELIVERED` | A copy kept only by forwarding found no peer |
| 400 | `ERR_INVALID_CLAIM` | Private-home record shape, bounds, policy, expiry, or signature is invalid |
| 403 | `ERR_CLAIM_MEMBER_MISMATCH` | Authenticated identity differs from `claim.member` |
| 403 | `ERR_CLAIM_LIMIT` | The live member cap is full, or the cutoff store is full and new claims are fail-closed |
| 429 | `ERR_BACKUP_HOME_NEW_OWNER_LIMIT` | The client address exhausted its rolling new-owner allowance; `Retry-After` gives the delay in seconds |
| 403 | `ERR_CERTIFICATE_REQUIRED` | A private-home write lacks a current certgate admission |
| 404 | `ERR_NO_CLAIM` | The caller has no current, unexpired private-home claim |
| 409 | `ERR_CLAIM_STALE` | `issuedAt` is not newer than the stored claim or release |
| 409 | `ERR_HOME_INCOMPATIBLE` | A connected named gateway has not negotiated private-home support |
| 503 | `ERR_CERTIFICATE_WATCH_UNAVAILABLE` | A private-home claim's certificate revocation watch cannot be retained |
| 500 | `ERR_CLAIM_STORE` | Private-home persistence failed |
| 429 | `ERR_SENDER_QUOTA_EXCEEDED` | Sender/recipient pair quota is full |
| 429 | `ERR_INBOX_QUOTA_EXCEEDED` | Configured recipient inbox quota is full |
| 429 | `ERR_NODE_STORE_FULL` | Node-wide message store quota is full |
| 429 | `ERR_RATE_LIMITED` | Messagebox request or live-stream cap exceeded |
| 503 | `ERR_MESSAGE_UNDELIVERED` | A send landed nowhere: not stored at this node, and not forwarded to any peer |
| 500 | `ERR_INTERNAL` | Internal messagebox operation failure; description and error are generic |

Every messagebox route, including the BRC-31 handshake and SSE endpoint, has a
separate per-client token bucket: 20 requests/second with a burst of 40. A
limited request includes `Retry-After: 1`. Live SSE streams are additionally
limited to 64 per client key, 16 per authenticated identity, and 10,000 across
the node. The BRC-31 handshake body is limited to 64 KiB; message request
bodies retain their separate 1 MiB limit. A declared handshake body over 64 KiB
is refused with 413. IPv6 clients share a client key by `/64`.

TypeScript clients that send raw-byte bodies over BRC-31 need `@bsv/sdk` 4.x or
later; earlier lines mangle those bodies and the signature check fails.

## Capability queues (v3.9.1+)

A queue lets a sender reach an identity without logging in. In `capability`
mode the sender presents the queue secret. In `paid` mode anyone may request a
one-use quote and send after paying the node fee by any method the node offers.
The owner may also set a toll paid directly to a single-use P2PKH locking
script the node derives from a BRC-29 key ID in the owner's claim pool. Each accepted send lands in the owner's messagebox
on that node through the messagebox store, so `/listMessages`,
`/acknowledgeMessage`, `/messages/subscribe` and the messagebox TTL apply.

The node keeps no sender identity: not in its database, its logs, its counters
or the message. Every queue message has the sender `queue:<id>`, which only the
owner can map to a queue. A queue send is never forwarded or gossiped to a mesh
peer. The body is opaque UTF-8 text of at most 1 MiB; the node checks only its
size and encoding. Anything that must stay private from the node should be
encrypted by the sender, for example with BRC-78. `[capbox] enabled = false`
turns every queue route off (404 `ERR_QUEUES_DISABLED`).

| Endpoint | Method | Auth | Description |
|----------|--------|------|-------------|
| `/q/{id}` | POST | capability secret, or node payment plus `X-Anvil-Quote` | Send one message to the queue |
| `/q/{id}/quote` | POST | none | Take and durably bind one single-use toll script for a paid queue |
| `/q/{id}`, `/q/{id}/quote` | OPTIONS | none | CORS preflight; includes queue and payment headers |
| `/queues/create` | POST | BRC-31 only | Create a queue; the answer holds its secret, once |
| `/queues/rotate` | POST | BRC-31 only | Capability-mode queues only: issue a new secret; the old one works for `capbox.rotation_grace_seconds`. A paid queue has no secret, so it gets `400 ERR_INVALID_QUEUE_OPTION` |
| `/queues/revoke` | POST | BRC-31 only | End a queue at once |
| `/queues/list` | POST | BRC-31 only | The caller's queues |
| `/queues/options` | POST | BRC-31 only | Change a live queue's options |
| `/admin/boxes`, `/admin/boxes/suspend`, `/admin/boxes/resume` | GET, POST | operator | Operator suspend; see [Admin API](operator/admin-api.md) |
| `/admin/push`, `/admin/push/remove` | GET, POST | operator | Operator list and removal of web push devices; see [Admin API](operator/admin-api.md) |
| `/admin/alerts/test` | POST | operator | Sends one test to the alert webhook, the monitor ping and, when named, the monitor fail URL. Body optional: `{"targets":["webhook","ping","fail"]}`. 200 `{"results":[{"target","sent","error"?}]}` with a fixed `error` code; 400 `ERR_ALERT_TEST_INVALID`; 409 `ERR_ALERT_TEST_NOT_CONFIGURED` or `ERR_ALERT_TEST_RESTART_PENDING`; 429 `ERR_ALERT_TEST_RATE` with `Retry-After`. `ERR_ALERT_TEST_RESTART_PENDING` also covers a webhook test while `ops.alert_label` is pending a restart. A full four-send test can take about 100 s: allow that in a client or proxy, or test one target at a time; the ping and fail probes follow redirects like the heartbeat, the webhook does not. See [Admin API](operator/admin-api.md) |

### POST /q/{id}

| Request header | Meaning |
|---|---|
| `X-Anvil-Capability` | The queue secret (64 hex characters) |
| `X-Anvil-Sender-Signature` | Secure-on-first-use queues only: hex BRC-77 signature, verifiable by anyone, over the preimage below |
| `X-Anvil-Sender-Time` | Secure-on-first-use queues only: the signed time in unix seconds, within 300 seconds of the node's clock |
| `X-Anvil-Quote` | Paid queues only: the `quote_id` from `POST /q/{id}/quote` |
| `X-Bsv-Quote` | The same quote ID when an authenticated BRC-105 client only permits `X-Bsv-*` extension headers |

The body is the message, sent as is (any content type). A success is
`200 {"status":"success","messageId":"..."}`.

For a paid queue, first `POST /q/{id}/quote` with no body. A success names a
short-lived `quote_id`, `expires_at`, `node_fee_sats`, `toll_sats`, and, when
the owner set a toll, `locking_script_hex`. The key ID behind that script is
atomically removed from the pool and bound before the answer is returned. Expiry burns
it; it is never put back or handed out again.

Send the same opaque body to `/q/{id}`, name the quote in `X-Anvil-Quote`, and
use any offered node-payment rail (direct `X-Bsv-Payment`, BRC-121, or
BRC-105; use `X-Bsv-Quote` for that authenticated request). The payment
transaction must have one output of at least `toll_sats`
whose locking script is byte-for-byte `locking_script_hex`. Paying a different
script, splitting the amount across outputs, underpaying, or reusing the node
fee output for the toll is refused. The quote is durably marked used before
the message is stored, so it cannot buy two sends. A BRC-105 payment over
8 KiB may arrive as a BRC-118 multipart form
([large payments](PAYMENTS.md#large-brc-105-payments)); a message
that is empty or not UTF-8 text is refused with `400 ERR_INVALID_MESSAGE_BODY`
before an authenticated caller is offered BRC-105, and so is a send with no
quote ID or one no quote could have (not 32 hex characters, or naming a toll
above the coin supply), with `404 ERR_TOLL_QUOTE_INVALID`, on either payment
transport (v3.10.1 offered first and refused after settlement). An unknown,
used or expired quote is still decided after settlement.

Each quote's binding (its script, expiry and used flag only) is kept, used or
not and across restarts, until `expires_at` plus one quote TTL
(`capbox.toll_quote_ttl_seconds`, 300 by default). Until then a presented quote
gets its exact answer: `409 ERR_TOLL_QUOTE_USED` once it has admitted a send,
otherwise `410 ERR_TOLL_QUOTE_EXPIRED` from `expires_at` on. From `expires_at`
plus one TTL the binding is deleted, and the quote answers
`404 ERR_TOLL_QUOTE_INVALID` whether or not the deletion has run yet.

An unknown, malformed, revoked, expired or suspended queue, a queue whose owner
is suspended, and a missing or wrong secret all get the same answer: `404`
with these exact bytes and the same headers. A paid queue in any of those
states gets it before any payment is asked for.

```json
{"status":"error","code":"ERR_QUEUE_REFUSED","description":"The queue refused the message.","error":"The queue refused the message."}
```

The node does the same number of record decodes and exactly four constant-time
secret comparisons, padded with dummy hashes, on each of those paths. A known
ID still makes a LevelDB hit while an unknown ID makes a miss; IDs are 128
random bits, so existence cannot be probed without the ID. State, sender
signature, rate and quota checks happen only after the comparisons. A replaced
secret keeps working until `previous_secret_valid_until` and is refused from
that second on.

Secure-on-first-use (`secure_first_use: true`) makes a queue accept only signed
sends. The first valid signed send binds its signing key, and every later send
must be signed by the same key. Prefer a dedicated per-queue child key derived
with BRC-42, using an application-defined BRC-43 protocol ID and a
queue-specific key ID; never sign with an identity key. The node stores only an
HMAC-SHA-256 binding digest under a node-local key kept outside the capability
database and never shows it; the owner sees only `sender_bound`. Turning the
option off forgets the binding. The signed text is UTF-8, with `\n` line
separators and no trailing newline:

```text
anvil-queue-send/v1
<queue id>
<X-Anvil-Sender-Time value>
<lowercase hex SHA-256 of the body>
```

With `@bsv/sdk`, `SignedMessage.sign(Utils.toArray(preimage, 'utf8'), senderKey)`
(no verifier, so anyone can verify) produces the signature; send its hex form. The go-sdk
equivalent is `message.Sign(preimage, senderKey, nil)`.

### Owner routes

All owner routes take a JSON body of at most 16 KiB, refuse unknown fields with
`400 ERR_INVALID_QUEUE_OPTION`, and answer for the authenticated identity only.
They have no operator-token fallback. Another identity's queue, an unknown
queue, and a revoked or expired queue all get `404 ERR_QUEUE_NOT_FOUND`.

`POST /queues/create` takes these optional fields; omitted ones take the node
defaults, and a number may not exceed the node's `[capbox]` ceiling:

| Field | Meaning |
|---|---|
| `mode` | `capability` (the default), or `paid`. A paid queue returns no capability secret and always requires a node-fee payment. |
| `message_box` | The owner's message box sends land in; default `capbox.default_message_box` (`queue`). The messagebox name rules apply. |
| `expires_at` | Unix seconds after which the queue refuses sends; `0` or absent means never |
| `rate_per_minute` | Sends per minute, 1 through `capbox.box_rate_per_minute` |
| `max_messages`, `max_bytes` | Messages and body bytes the queue may hold, 1 through `capbox.box_max_messages` and `capbox.box_max_bytes` |
| `secure_first_use` | `true` turns on secure-on-first-use; refused on a paid queue with `400 ERR_SECURE_FIRST_USE_PAID` |
| `toll_sats` | Paid queues only: the owner toll in satoshis; `0` clears it. At most 2,100,000,000,000,000. |
| `toll_pool_id` | With a non-zero toll: one of this identity's claim pools. Existing items must all be BRC-29 key IDs (`<prefix> <suffix>`), no two the same; otherwise `400 ERR_TOLL_SCRIPT_INVALID`. |

The capability-mode answer is
`{"status":"success","queue":{...},"secret":"..."}`. A paid-mode answer
omits `secret`. The node stores only a capability secret's SHA-256, so it can't
be shown again; rotate to get a new one. The `queue` object has `id`, `kind`
(`queue`), `mode`, `sender`
(`queue:<id>`), `message_box`, `created_at`, `expires_at`, `revoked_at`,
`expired`, `suspended`, `rate_per_minute`, `max_messages`, `max_bytes`,
`secure_first_use`, `sender_bound`, `previous_secret_valid_until`,
`stored_messages`, `stored_bytes`, and, when set, `toll_sats` and
`toll_pool_id`. It never holds a secret, a secret hash or a bound key.

Create needs a messagebox homed here: an owner whose current `tm_messagebox`
advertisements all name another host gets `409 ERR_OWNER_NOT_HOMED`. Where
`[messaging] require_sender_certificate` is on, create needs the same
certificate admission as `/sendMessage` (`403 ERR_SENDER_CERTIFICATE_REQUIRED`).
An owner at `capbox.max_boxes_per_owner` gets `429 ERR_QUEUE_LIMIT`; a revoked or
expired queue counts until its stored messages are acknowledged or expire.

| Route | Body | Answer |
|---|---|---|
| `/queues/rotate` | `{"id":"..."}` | Capability-mode queues only: `{"status":"success","secret":"...","previous_secret_valid_until":N}`. A paid queue has no secret; rotating it is refused with `400 ERR_INVALID_QUEUE_OPTION`. |
| `/queues/revoke` | `{"id":"..."}` | `{"status":"success","revoked":true}`; every secret stops at once |
| `/queues/list` | empty or `{}` | `{"status":"success","queues":[...]}` |
| `/queues/options` | `{"id":"...", ...}` with any create field except `mode` | `{"status":"success","queue":{...}}` |

At most four secrets can be live for one queue. If another rotation would end a
still-promised grace period early, it is refused with
`429 ERR_QUEUE_ROTATION_LIMIT`; `Retry-After` gives the seconds until the next
rotation is allowed.

Stored queue messages stay in the owner's messagebox after a revoke, an expiry
or a suspension, until the owner acknowledges them or their TTL ends.

### Queue errors

The messagebox codes `ERR_RATE_LIMITED`, `ERR_INVALID_MESSAGE_BODY`,
`ERR_MESSAGE_BODY_TOO_LARGE`, `ERR_INTERNAL`, `ERR_BRC31_REQUIRED` and
`ERR_SENDER_CERTIFICATE_REQUIRED` keep their meanings. The queue routes add:

| HTTP | Code | Meaning |
|------|------|---------|
| 404 | `ERR_QUEUE_REFUSED` | The one send refusal described above |
| 429 | `ERR_QUEUE_FULL` | The queue, the owner's byte quota or the messagebox quota is full until the owner acknowledges messages |
| 429 | `ERR_RATE_LIMITED` | The queue's per-minute rate is spent (`Retry-After: 1`) |
| 403 | `ERR_SENDER_SIGNATURE_REQUIRED` | A secure-on-first-use queue got no valid signature, a stale time, or a key other than the bound one |
| 404 | `ERR_QUEUES_DISABLED` | `[capbox] enabled` is off on this node |
| 409 | `ERR_TOLL_POOL_EMPTY` | A paid queue needs a toll script and its pool has none; there is no fallback |
| 409 | `ERR_TOLL_SCRIPT_INVALID` | The quote route: the next pool item cannot become a toll script (bad key ID, or it derives the node's own payee) |
| 402 | `ERR_PAYMENT_REQUIRED` | A paid send carried no payment for the node fee |
| 429 | `ERR_RATE_LIMITED` | The quote route: the node holds `capbox.toll_max_bindings` quote bindings; `Retry-After: 60`, no pool item was taken |
| 402 | `ERR_TOLL_PAYMENT_REQUIRED` | The transaction omits, underpays, or pays a different script from the quote |
| 404 | `ERR_TOLL_QUOTE_INVALID` | The quote is unknown or malformed, or its binding is past `expires_at` plus one quote TTL |
| 410 | `ERR_TOLL_QUOTE_EXPIRED` | The quote expired unused, within one quote TTL of `expires_at`; its script remains burned |
| 409 | `ERR_TOLL_QUOTE_USED` | The quote already admitted a send (answered until `expires_at` plus one quote TTL) |
| 503 | `ERR_PAID_QUEUE_UNAVAILABLE` | The node has no positive fee and payment gate for this paid queue |
| 409 | `ERR_OWNER_NOT_HOMED` | The owner's messagebox is homed on another node |
| 429 | `ERR_QUEUE_LIMIT` | The owner holds `capbox.max_boxes_per_owner` queues |
| 429 | `ERR_QUEUE_ROTATION_LIMIT` | Four secrets are still live; `Retry-After` gives the seconds until the next rotation is allowed |
| 400 | `ERR_SECURE_FIRST_USE_PAID` | Secure-on-first-use was asked for on a paid queue |
| 400 | `ERR_INVALID_QUEUE_OPTION` | The body is malformed, has an unknown field, or an option is out of range; or `/queues/rotate` named a paid queue |
| 404 | `ERR_QUEUE_NOT_FOUND` | No live queue with that ID belongs to the caller (or, on an admin route, no box has that ID) |
| 403 | `ERR_OWNER_SUSPENDED` | The operator has suspended the caller's queues, so it can't create one |

`/q/{id}` shares the messagebox per-client token bucket (20 requests/second,
burst 40). The public `/stats` traffic block counts accepted sends as
`queue_sends_accepted`; refused sends (`queue_sends_refused`) are in the
operator view only. Both are totals with no queue, owner or sender.

## Feeds (v3.9.1+)

A feed has one owner who posts and many members who read. The owner posts
opaque ciphertext over BRC-31. Each member holds a read secret the owner
issued. Reading needs no login. Posts are never gossiped or forwarded to a
mesh peer. The node stores a post as sent and never reads it. Limits and codes
are in [Settings](operator/settings.md#v391-feed-keys). Feeds need
`capbox.enabled` and `feeds.enabled`; otherwise the routes answer
`404 ERR_FEEDS_DISABLED`.

| Endpoint | Method | Auth | Body | Answer |
|---|---|---|---|---|
| `/feeds/create` | POST | BRC-31 | `{}` or any of `max_age_seconds`, `max_posts`, `max_bytes` | `{"status","feed":{id,kind,created_at,max_age_seconds,max_posts,max_bytes,suspended,stored_posts,stored_bytes,members}}` |
| `/feeds/list` | POST | BRC-31 | `{}` | `{"feeds":[...]}` |
| `/feeds/delete` | POST | BRC-31 | `{"id"}` | `{"deleted":true}` |
| `/feeds/issue` | POST | BRC-31 | `{"id"}` | `{"member_id","secret"}`; the secret is shown once |
| `/feeds/revoke` | POST | BRC-31 | `{"id","member_id"}` | `{"revoked":true}` |
| `/feeds/rotate` | POST | BRC-31 | `{"id","member_id"}` | `{"secret","previous_secret_valid_until"}`; the old secret works until then |
| `/feeds/members` | POST | BRC-31 | `{"id"}` | `{"members":[...]}`; never a secret |
| `/feeds/post` | POST | BRC-31 | `{"id","ciphertext"}`; a non-empty UTF-8 string | `{"post":{"id","time"}}` |
| `/feeds/posts` | POST | BRC-31 | `{"id","since"?,"after"?}` | `{"posts":[{id,time,ciphertext}],"more","next"?}` |
| `/feeds/unpost` | POST | BRC-31 | `{"id","post_id"}` | `{"deleted":true}` |
| `/f/{id}` | GET, OPTIONS | read secret | — | as `/feeds/posts` |

The owner is the authenticated identity. The operator token is not accepted,
so only the owner posts. Create needs the owner's message box to be homed on
this node (`409 ERR_OWNER_NOT_HOMED` otherwise).

`GET /f/{id}?since=<unix seconds>&after=<post id>` takes the secret in the
`X-Anvil-Capability` header, never the query string. `since` and `after` set
the first post returned; the later of the two wins. A malformed value is
`400 ERR_INVALID_FEED_REQUEST`. A page returns `{"status":"success","posts":[...],"more":bool,"next":"<last post id>"}`.
When `more` is true, ask again with `after=<next>`.

With `Accept: text/event-stream` the same path is a stream. It sends the
backlog, then each new post as `id: <post id>` and `data: {"id","time","ciphertext"}`,
with `: ping` comments between. A client that reconnects with `Last-Event-ID`
(or `after`) resumes from that post. A revoked secret, a rotation past its
grace, a suspension or a delete ends a stream within one second.

Every refused read is the same `404 ERR_FEED_REFUSED` with the same body: a
wrong, missing, revoked or expired secret, an unknown feed, and a suspended
feed or owner. The route answers the CORS preflight and sends
`Cache-Control: no-store`.

## Claim pools (v3.9.1+)

A pool is a set of opaque single-use items and an optional reusable fallback.
The behaviour, the toll use and every code are in
[Claim pools](operator/claim-pools.md). Routes:

| Endpoint | Method | Auth | Body | Answer |
|---|---|---|---|---|
| `/pool/{id}/claim` | POST, OPTIONS | none, or a queue capability in `X-Anvil-Capability` | none | `{"status":"success","item":"<base64>"}` |
| `/pools/create` | POST | BRC-31 | `{}` | `{"pool":{"id",...}}` |
| `/pools/publish` | POST | BRC-31 | `{"pool","items":[base64]}` | `{"item_ids":[...]}`; all or none |
| `/pools/list` | POST | BRC-31 | `{}` or `{"pool"}` | the owner's pools, or one pool with its item IDs; never item content |
| `/pools/remove` | POST | BRC-31 | `{"pool","item"}` | `{"removed":true}` |
| `/pools/delete` | POST | BRC-31 | `{"pool"}` | `{"deleted":true}` |
| `/pools/fallback` | POST | BRC-31 | `{"pool","item"}` or `{"pool","clear":true}` | `{"fallback":bool}` |

A claim with no valid capability, or none left to take, gets the fallback. An
unknown, suspended or malformed pool gets `404 ERR_POOL_REFUSED`; a pool with
nothing to give gets `404 ERR_POOL_EMPTY`; too many claims get
`429 ERR_RATE_LIMITED` with `Retry-After`. Pools are off with the queue store
(`404 ERR_QUEUES_DISABLED`).

## Owner relay (v3.9.1+)

`POST /relay/q` (BRC-31) posts a body to a public queue on another host so the
destination sees this node's address, not yours. By default only the node's
operator may use it; the operator can also list identities (`relay.allow =
"listed"`) or open it to any identity the node admits (`relay.allow = "open"`).
The member-certificate gate and operator suspension apply in every mode. An
identity `relay.allow` does not admit gets `403 ERR_RELAY_NOT_ALLOWED` before
anything is spent.

Request body (JSON):

| Field | Meaning |
|---|---|
| `to` | `https://<public host>[:port]/q/<id>`, exactly that shape; a name that can only be local (a single label, or one ending in `.local`, `.localdomain`, `.internal`, `.home.arpa`, `.lan`, `.home`, `.intranet`, `.corp` or `.private`) is `ERR_RELAY_DESTINATION_REFUSED` |
| `contentType` | media type for the destination request |
| `body` | the body, base64; at most `relay.max_body_bytes` decoded |
| `headers` | pass-through headers: `X-Anvil-Capability`, `X-Bsv-Payment`, `Authorization` with the `PrivateToken` scheme, and `x-bsv-channel-*` names |

After the request parses and is admitted, the answer is always `200` with
`{"status","contentType","body","headers"}`: the destination's status and
content type, its body as base64 (at most 64 KiB), and its `x-bsv-payment-*`
and `x-bsv-channel-*` answer headers. Check the inner `status`, not the outer
one. The node never pays for you. Refusals before the call, such as
`ERR_RELAY_DESTINATION_REFUSED`, `ERR_RELAY_HEADER_REFUSED`,
`ERR_RELAY_BUSY`, `ERR_RELAY_RATE_LIMITED`, `ERR_RELAY_HOST_BUSY` and
`ERR_RELAY_UNREACHABLE`, use the statuses in
[Settings](operator/settings.md#v391-owner-relay-keys). After a free hourly
allowance is spent, the route offers BRC-105 payment for `relay.price_sats`
(`402 ERR_PAYMENT_REQUIRED`), and the paid attempt is not refunded if the
destination fails. The challenge advertises `header, multipart`: a payment over
8 KiB may arrive as a BRC-118 multipart form
([large payments](PAYMENTS.md#large-brc-105-payments)).

## Web push devices (v3.9.1+)

An owner registers a browser push subscription so a message-box arrival, or a
send to one of the owner's queues, wakes the device with an empty push. All
three routes are BRC-31 only. See [Settings](operator/settings.md#v391-push-keys)
for the keys and every code.

| Endpoint | Method | Body | Answer |
|---|---|---|---|
| `/registerDevice` | POST | `{"deviceId","platform":"web","subscription":{"endpoint","keys":{"p256dh","auth"}},` one of `"messageBox"` or `"queue"`, optional `"vapid":{"privateKey","publicKey"}}` | `{"status":"success","deviceId","message":"Device registered."}` |
| `/unregisterDevice` | POST | `{"deviceId"}` | `{"status":"success","deviceId","message":"Device unregistered."}` |
| `/devices` | GET | none | `{"status":"success","devices":[...]}` |

Any platform other than `web` answers `400 ERR_PLATFORM_UNSUPPORTED`; the node
holds no FCM credentials. The endpoint must be a public `https` URL; a name that can only be local (a single label, or one ending in `.local`, `.localdomain`, `.internal`, `.home.arpa`, `.lan`, `.home`, `.intranet`, `.corp` or `.private`) is refused like a private address. The list
shows the endpoint's origin only, never the full endpoint or a key. The node's
VAPID public key is `web_push.vapid_public_key` in `/.well-known/anvil`.

## Oblivious HTTP gateway (v3.9.1+)

| Endpoint | Method | Description |
|---|---|---|
| `/.well-known/ohttp-gateway` | GET | The current key configuration, `application/ohttp-keys`, `Cache-Control: no-store` |
| `/.well-known/ohttp-gateway` | POST | An RFC 9458 request, `Content-Type: message/ohttp-req`; the answer is `message/ohttp-res` |
| `/.well-known/ohttp-gateway` | OPTIONS | CORS preflight |

The decrypted Binary HTTP request runs through the node's normal routes with
no client address. It may target only this node, not the gateway itself, and
may not stream. An inner failure answers inside the encrypted response. An
unknown key ID answers `422` with the problem type
`https://iana.org/assignments/http-problem-types#ohttp-key`: fetch the key
configuration again. The outer codes are in
[OHTTP gateway](operator/ohttp.md). Off, both methods answer
`404 ERR_OHTTP_DISABLED`. Operators read the key IDs with `GET /admin/ohttp`
and rotate with `POST /admin/ohttp/rotate`; no route returns private key
material.

## Proof and Content Endpoints

| Endpoint | Method | Auth | Description |
|----------|--------|------|-------------|
| `/tx/{txid}/beef` | GET | No | BEEF proof for a transaction. `Accept: application/octet-stream` returns raw bytes. |
| `/headers/tip` | GET | No | Current BSV header-chain tip: `{height, hash}` |
| `/headers/range` | GET | No | N consecutive raw 80-byte block headers. Query: `from`, `count` (1..50). JSON default; `Accept: application/octet-stream` returns `count × 80` raw bytes. Used by SPV proof-builders. An out-of-tip range returns 400 with `range exceeds local tip` and `tipHeight`. |
| `/getPresentHeight` | GET | No | Chaintracks-compatible current header height |
| `/findHeaderHexForHeight?height=N` | GET | No | Chaintracks-compatible parsed header lookup by height |
| `/findHeaderHexForBlockHash?hash=H` | GET | No | Chaintracks-compatible parsed header lookup by display-order block hash |
| `/getChain` | GET | No | Chaintracks v1: `{status,value:"main"}` |
| `/getInfo` | GET | No | Chaintracks v1: `{status,value:{chain,heightBulk,heightLive,storage,bulkIngestors,liveIngestors,packages}}` |
| `/findChainTipHeaderHex` | GET | No | Chaintracks v1: tip header object (same shape as `/findHeaderHexForHeight`) |
| `/findChainTipHashHex` | GET | No | Chaintracks v1: tip hash, display-order hex |
| `/getHeaders?height=N&count=M` | GET | No | Chaintracks v1: concatenated 80-byte wire headers as one hex string; truncates at the tip, `count` clamped to 2000 |
| `/content/{txid}_{vout}` | GET | No | Raw content from a transaction output |
| `/content/{origin}?seq=N` | GET | No | Tracked origin spend sequence (`0` origin, every later location including plain transfers, `-1` current location) |
| `/content/{outpoint}:N` | GET | No | Tracked spend sequence relative to the outpoint in the path |
| `/content/{pointer}/{path...}` | GET | No | ORDFS-compatible directory paths for an `ord-fs/json` site map |

For a sequence location without an inscription, the response body is the most
recent inscription at or before that location. `X-Outpoint` still names the
sequence location. The `:N` path form and its relative numbering follow
ORDFS; the query form remains supported. For an origin outpoint, `:N` and
`?seq=N` resolve identically.

`seq=-1` sends `Cache-Control: no-store`. An explicit sequence sends
`public, max-age=31536000, immutable` only when its location is mined and has
at least six confirmations on this node's best chain. Pending, shallow, or
not-provably-deep locations use the configured short max-age. This is a safety
divergence from ORDFS's all-explicit-sequences policy: a shallow mapping can
still be rolled back by a reorganization.

Every sequence response sends `X-Ord-Seq`, counted from the tracked origin,
including when the path starts at a later outpoint.

The ordinary `/content` route keeps its content cache policy when no read-token
gate applies. When a read-token gate is configured for the request, the answer
is credential-dependent and uses `Cache-Control: private, no-store`.

HTTPS `/content/` responses served on a gateway's configured API IP hosts carry
the following header. It also applies on the API listener when the Host matches
a configured API IP.

```http
Content-Security-Policy: sandbox allow-scripts allow-forms allow-popups allow-popups-to-escape-sandbox allow-downloads allow-modals
```

The gateway's plain-HTTP listener on port 80 answers ACME HTTP-01 challenges
and redirects other requests for allowed hosts to HTTPS (308). The redirect
carries no content payload or sandbox header.

Every raw transaction fetched to serve `/content` is decoded and its bytes are
hashed before use. A transaction whose computed txid does not match the
requested txid is rejected.

When `content.isolated_host` is set, each inscribed application has a distinct
browser origin at `https://<label>.<isolated_host>/`. The label is the
application's origin outpoint: the 32 txid bytes in display order encoded with
the RFC 4648 base32 alphabet in lowercase without padding (52 characters), a
hyphen, and the decimal vout. A tracked version chain keeps the label of its
first outpoint, so browser storage and browser-wallet permissions survive an
application update while remaining separate from other applications. If the
origin is untracked or origin resolution is unavailable, the requested
outpoint gets its own label instead; grants do not carry to another version.

On the main node host, only a `GET /content/...` request carrying both
`Sec-Fetch-Mode: navigate` and `Sec-Fetch-Dest: document` redirects to that
label host. The 302 keeps the complete path and query. Fetch/XHR, subresources,
HEAD, requests without those fetch-metadata headers, and `?raw` reads stay on
the main host. On a label host, `/` redirects to the origin's latest directory
form. A different app's `/content` page or frame redirects to that app's label
host, retaining its path and query. Other foreign content stays in place with
`Content-Security-Policy: sandbox`, so a document rendered by a browser without
fetch metadata has an opaque origin. An app made of several inscribed pages
keeps one origin when its pages are reached through its site-map directory form
or as tracked versions of its origin. Every label-host response also sends
`Origin-Agent-Cluster: ?1`; API routes otherwise remain served in place.

With `content.isolated_host` empty (the default), `/content` pages on the
ordinary node host share its browser origin, including storage and
browser-wallet permissions. The gateway IP sandbox gives pages served on
configured API IP addresses opaque origins.

### Site maps (ORDFS-compatible)

On an allowed site host, a pin-aware latest inscription with content type
`ord-fs/json` maps real request paths to inscriptions.

The API host also serves ORDFS-compatible directory paths. Here, `pointer` may
be any locator accepted by the ordinary `/content/{origin}` route.

Directory pages follow the same browser-origin rules as other `/content/`
responses. Versioned directory responses for an invalid map or missing map
path keep `Access-Control-Allow-Origin: *` and advertise `X-Outpoint`,
`X-Site-Map`, `X-Origin` and `X-Ord-Seq` in
`Access-Control-Expose-Headers`. The error omits the identifier values and
the ETag.

| API request | Result |
|---|---|
| `/content/{pointer}` for a map | Redirect with 302 to `/content/{pointer}/index.html`, preserving the query string |
| `/content/{pointer}?raw` for a map | Return the raw map JSON; the presence of `raw` is enough and its value is ignored |
| `/content/{pointer}` for non-map content | Return the ordinary content response; `raw` has no effect |
| `/content/{pointer}/` | Serve the map's `index.html` entry |
| `/content/{pointer}/path` | Serve exact `path`; otherwise redirect with 301 to the trailing-slash path when `path/index.html` exists |
| `/content/{pointer}/path/` | Serve `path/index.html` |
| Missing map path | Serve `404.html` with status 404 when present; otherwise plain 404 |
| Directory path on non-map content | 404 |
| Any directory path with an invalid map | 502 `invalid site map` |

Directory matching uses the decoded request path and remains exact and
case-sensitive. Query strings are preserved by both directory redirects.

| Site request | Result |
|---|---|
| `/` | Serve the `index.html` entry, or 404 |
| `/path` | Serve exact `path`; otherwise redirect to `/path/` when `path/index.html` exists |
| `/path/` | Serve `path/index.html`, or 404 |
| Missing path | Serve `404.html` with status 404 when present; otherwise plain 404 |
| Any path with an invalid map | 502 `invalid site map` |

The map is a UTF-8 JSON object with at most 16,384 unique keys and a 4 MiB
body. Each value is a string containing `ord://TXID_VOUT` or bare
`TXID_VOUT`. Keys are case-sensitive relative paths of at most 512 bytes: no
leading slash or `content/` prefix, no empty, `.` or `..` segment, and no
`\`, `?`, `#`, or control character. A non-object, duplicate key,
non-string value, bad path, bad pointer, BOM, or trailing data invalidates the
whole map. A mapped `ord-fs/json` target is returned as JSON without another
map lookup.

A site map can list an ordinary JSON inscription at the reserved key
`_anvil/site.json`. The file can declare a fallback and a header in one object.

```json
{"v":1,"fallback":[{"prefix":"docs/","file":"index.html"}],"headers":{"Referrer-Policy":"no-referrer"}}
```

The file must be a UTF-8 object of at most 65,536 bytes, with no BOM or
duplicate members and with `v` written as the JSON integer `1`. Up to 64
fallbacks match the decoded path without its leading slash. After ordinary
map lookups and folder redirects, the longest matching prefix serves its
exact mapped file with status 200. Root and the reserved paths under
`content`, `_anvil` and `.well-known` are ineligible for fallback.

The supported headers are `Content-Security-Policy`,
`Strict-Transport-Security`, `Referrer-Policy` and `Permissions-Policy`.
They apply to successful entries, fallbacks, map redirects, map 404s and
conditional 304s on the site host. HSTS requires a valid `max-age` and TLS
terminated by the gateway ([RFC 6797 §7.2](https://www.rfc-editor.org/rfc/rfc6797#section-7.2)).
API directory responses and site-host `/content/` responses follow their
ordinary rules. When the gateway cannot fetch an eligible config, the site
map route answers 502 `site config unavailable` with `Cache-Control: no-store`.
`/_anvil/site.json` serves the mapped inscription's bytes.

Successful map responses, redirects, and conditional map-entry 304s carry
`X-Site-Map: MAP_OUTPOINT`. A site-root conditional 304 returned after a map
fetch failure carries only the ETag among the identifier and validator
headers. Successful and conditional entry responses use the entry's outpoint
for `X-Outpoint` and ETag, the site origin for `X-Origin`,
and the short site-root cache lifetime. Map errors, including 404s served
from `404.html`, omit content identifier headers and the ETag. Site roots and
map paths allow `Access-Control-Allow-Origin: *` and expose `X-Origin`, `X-Outpoint`, and
`X-Site-Map`; site-host `/content/` responses expose the first two. Map entries
also become roots of the site's scoped `/content/` walk, while direct mapped
path serving remains available if that walk reaches a configured bound.

A node's `[content] serve` setting can narrow what every `/content` form serves
(`"scoped"`) or close them (`"off"`). In scoped mode, a route serves a
transaction-folder transaction or an outpoint in the content scope of
`content.allow_origins` or `content.track_origins`. A scoped node also adds a
valid `api.explorer_origin` to that scope. A refused request gets the route's own
not-found answer: `404` "content not found"
for the plain form, `404` "origin not tracked by this node" for the sequence
forms. `/status` and `/stats` then carry a `content` field. See
[Which Content the API Serves](operator/content-serving.md).

Scoped upstream failures on `/content` are byte-identical to the route's
scope refusal. Timing still reflects the upstream walk for an allowed miss,
so operators who need to hide the tracked set use `"off"`. The authenticated
block bootstrap route answers the same neutral body, plus the
`Access-Control-Allow-Origin` header its authentication wrapper adds.
Doctor counts these failures with content refusals, and the operator log
records the reason.

`[content] serve` does not narrow `/tx/{txid}/beef` (above), the tip BEEF
`GET /data?topic=ordtip:v1` can carry, or `GET /data/subscribe?topic=ordtip:v1`'s live
stream of the same: all three keep working in every mode, including `"off"`. See
[What the switch does not narrow](operator/content-serving.md#what-the-switch-does-not-narrow)
for exactly what stays exposed and why.

For back-compatibility, a miss from `/findHeaderHexForHeight` retains its
existing response shape, unlike the canonical-shaped miss from
`/findHeaderHexForBlockHash`.

### Chaintracks v2

The public `/chaintracks/v2` route set provides `/network`, `/height`, `/tip`,
`/header/height/{height}`, `/header/hash/{hash}`, `/headers`, `/tip/stream`, and
`/reorg/stream`. Header and tip routes also have raw 80-byte `.bin` forms; the
range form is `/headers.bin?height=N&count=M`. Range requests are silently
truncated to the local tip and to 2,000 headers, returning HTTP 200 even when
the result is empty. The `.bin` range response reports the actual range in
`X-Start-Height` and `X-Header-Count`.

## Node-Signed Publishing

| Endpoint | Method | Auth | Description |
|----------|--------|------|-------------|
| `/node/publish` | POST | Bearer | Publish an envelope signed by the node's identity key |

Use this to publish metadata (`meta:<topic>`), identity (`identity:<pubkey>`),
and catalog entries without external signing tools. The node signs with its
identity key before storing.

## Overlay Endpoints

| Endpoint | Method | Auth | Description |
|----------|--------|------|-------------|
| `/lookup` | POST | No | Canonical lookup query |
| `/overlay/query` | POST | No | Legacy lookup query |
| `/overlay/lookup` | GET | No | SHIP peer discovery by topic |
| `/overlay/register` | POST | Bearer | Register a SHIP token |
| `/overlay/deregister` | POST | Bearer | Remove a SHIP peer |

`GET /overlay/lookup` serves the SHIP entries this node knows. A SHIP entry
learned from a peer is an unsigned claim: the `domain` for an identity is only
what whoever sent it said, and a peer's claim naming one of this node's own
keys, or this node's own origin on any topic (compared with lower-case scheme
and host, no trailing slash, default ports removed), is dropped and not
forwarded. The node's own entries are kept while its configuration names them.
Where signed evidence exists, such as a
heartbeat `api_url` (`evidence.heartbeat_url` on `GET /mesh/nodes`), that is
the trustworthy field; this route carries no such flag.

### Lookup readiness

`GET /listTopicManagers` and `GET /listLookupServiceProviders` include
`mode` in a declared entry's metadata when the booted declaration has it.
The value is the author's `strict` or `federated` term from BRC-183, Using
the Terms. Anvil defines the JSON member and leaves conformance to the author.
Adding or changing `mode` changes the declaration's byte fingerprint and
selects a new index generation. On startup the node builds that generation
from stored outputs before serving overlay traffic. It reports
`reindex_suggested` if the rebuild is incomplete and retries at the next
start. If an index has current coverage and is marked dirty, stop the
daemon and run `anvil topic reindex MANAGER`.
Version 3.10.x refuses `mode` as an unknown member and names outside its
grammar with `bad_name`. Wait until every host runs v3.11.0 before using
either feature. Remove `mode` before downgrading.

For the listed service `ls_users`, complete mode lists the node's indexed
candidates and reports `X-Overlay-Complete: false` in v3.11.0. Certification
is planned for v3.12.0.

`POST /lookup` and `POST /overlay/query` include the Anvil response header
`X-Overlay-Gasp-Topic-Sync-Done` when the answering lookup service has a known
topic binding. The header is `true` once every bound topic has completed a GASP
sync with each of its peers in a run since this process started. A run that
covers a topic with no peers counts as a successful sync for that topic.

For a known binding, the header starts at `false` after a restart. Readiness
is sampled before the lookup reads the local index. A later failed run leaves
previously completed topics ready. Browsers can read the header through CORS.
The existing `X-Overlay-Gasp-Initial-Sync-Done` header still reports node-wide
readiness, so it can be `false` while a lookup's topic readiness is `true`.
For an answer from a service with a known topic binding, the header is also
`false` while index completion work is pending for that service's topics, or
while the node cannot read that work's state. Pending work for other topics
does not affect the header on that answer.
Before a service is selected, or for a service with no known binding, the
header is `false` while any index completion work is pending or unreadable.
`/status` and the doctor continue to report node-wide pending work.

### Lookup pages

`POST /lookup` and `POST /overlay/query` return up to 10,000 outputs and no
more than 8 MiB of encoded response data per page. A request without an
`X-Overlay-Cursor` header always receives the first page. Send the
`X-Overlay-Cursor` value from a truncated response with the same query,
route, and response format. The cursor resumes at the next selection
position, even when the previous page returned zero outputs. For a stable
selection, each output the node can return appears once, in order, across
the followed pages.

`X-Overlay-Truncated: true` means another page is available. The accompanying
`X-Overlay-Cursor` response header is the offset for that next request.
`X-Overlay-Omitted` counts outputs that exceed the 8 MiB allowance on their
own. It may be present with either a final or a truncated page. A page with
one individually oversized output and no other selected outputs carries
only `X-Overlay-Omitted` among the pagination headers. For services that
accept `limit`, a small value keeps the page under the count cap. Larger
outputs can still hit the byte cap.

The canonical resolver and the wallet-toolbox callers that use it ignore
`X-Overlay-Truncated`, `X-Overlay-Cursor`, and `X-Overlay-Omitted`.
Clients that need every available page must read the headers and follow the
cursor themselves. See [LookupResolver.ts](https://github.com/bsv-blockchain/ts-sdk/blob/9e3ede6b6302480005259ca36cbc73d9b6509d53/src/overlay-tools/LookupResolver.ts#L146-L190)
and [the wallet-toolbox resolver call](https://github.com/bsv-blockchain/wallet-toolbox/blob/320a82b59e7cf0207698cb96b5bfe260a2f9e45a/src/CWIStyleWalletManager.ts#L477-L495).

An empty JSON `output-list` from `POST /lookup` contains `"outputs":[]`
(BRC-24, Overlay Network Node Processing Steps, step 4).

A lookup service can return a fixed error code with its HTTP status.
`POST /lookup` includes the code in `{"status":"error","message":"…","code":"…"}`.
`POST /overlay/query` uses `{"error":"…","code":"…"}`. These shapes also
apply with `X-Overlay-Want-Complete: 1`.

For `ls_identity`, `offset` skips eligible matches and `limit` defines the
window before transport paging. The cursor is a position within that window.
To page across concurrent inserts, omit `limit` and follow the cursor through
the terminal page, or choose a limit whose results fit in one transport page.
With stable order and no deletions, an open-ended traversal may repeat up to
one match per matching insert and includes each still-live pre-insert match.
With a finite window spanning multiple pages, a matching insert ahead of the
window can push a live tail match out. A deletion can also shift a live match
before the cursor. For example, after a first page of `[A,B]`, deleting A
makes cursor 2 resume at D in `[B,C,D]`. A rescan that needs to examine more
than 50,000 candidates can return `400 query_too_broad`.

### Complete lookup answers

Send `X-Overlay-Want-Complete: 1` on `POST /lookup` or
`POST /overlay/query`. Successful responses carry `X-Overlay-Complete`
and, when the service knows the exact number of eligible matches,
`X-Overlay-Total`. These headers also apply to binary aggregation.
The daemon allows the request header and exposes both response headers
through CORS. Front ends must pass through the headers and the CORS lists.

When a service or query falls back to a bounded answer, both routes return
the ordinary page and its pagination headers, plus `X-Overlay-Complete: false`.
Follow a returned cursor without the opt-in header.

Clients should count decoded outputs that resolve to their selected
outpoints. Treat an answer as complete only when
`X-Overlay-Complete: true` is explicit and the count equals
`X-Overlay-Total`. Before acting on an absence, also require the relevant
readiness headers to show settled sync. Missing completeness, count, or
readiness evidence is insufficient to establish absence.

`ls_users` complete mode enumerates every indexed candidate the node holds
for the selector. In v3.11.0, all three selectors report
`X-Overlay-Complete: false`. Certification is planned for v3.12.0.
A `presentationHash` or `recoveryHash` can match several candidates, which
the host enumerates oldest first by admission time, then transaction ID
and numeric output index. The total describes one local indexed view.
An indexed candidate that cannot be hydrated or written still contributes
to the total.
The host attempts at most 10,000 hydrations and limits the final hash
answer to 2 MiB. An `outpoint` query keeps the legacy budget and reports
a total of zero or one. The other built-in services return their usual
answers with `X-Overlay-Complete: false` and no total.

Declared lookups enumerate matches from one index snapshot in the declared
order, ignoring the default paging window. They attempt at most 10,000
hydrations and limit the final answer to 2 MiB. A dirty, rebuilding, or
otherwise unsettled index returns `X-Overlay-Complete: false`. At startup the
node automatically rebuilds indexes with a missing or outdated coverage
marker from stored outputs. A partial or failed rebuild leaves completeness
false, appears in doctor, and is retried at the next start. Sidecar-bound
lookups keep their usual answers and budget with `X-Overlay-Complete: false`
and no total.

- HTTP 400 `bad_complete` covers any opt-in value other than a single
  `1`, or an integer `X-Overlay-Cursor` supplied with the opt-in.
- HTTP 400 `paging_conflict` means a complete-mode declared query supplied
  a declared paging member. Custom names, aliases, and null values count.
- HTTP 503 `lookup_incomplete` means the host could not finish enumeration.
- HTTP 503 `candidates_over_limit` means the query exceeded the candidate limit.

O-C1 records that this release omits host-side hash ownership and reservation
from BRC-188 §§9.2–9.3. O-C2 is the complete-answer extension to BRC-24
and BRC-188 §10, comprising the HTTP headers and oldest-first enumeration.
Hosts that omit the headers provide no completeness evidence.

BRC-188 §10 alignment is deferred to v3.12.0. The current lookup applies
selector precedence without validating every supplied selector against the
§10 rules. Ordinary Go JSON encodes BEEF as base64, while §10 specifies a
byte array. A hash query without the opt-in returns at most one result,
the newest indexed match.
§10 specifies up to 100 of the newest indexed matches. See
[BRC-188](https://github.com/bitcoin-sv/BRCs/blob/c2cfa5d78d4588fa4c794025eb9de0185af3fee9/wallet/0188.md)
and [BRC-24](https://github.com/bitcoin-sv/BRCs/blob/c2cfa5d78d4588fa4c794025eb9de0185af3fee9/overlays/0024.md).

### SHIP and SLAP discovery lookups

`ls_ship` and `ls_slap` answer `POST /lookup` as the canonical services do:
`{"type":"output-list","outputs":[{"beef":[...],"outputIndex":N}]}`. Each
`beef` is the advertisement's transaction, and `outputIndex` is the SHIP or
SLAP PushDrop in it (fields: protocol, identity key, domain, topic or service,
signature), so an SDK lookup resolver or broadcaster reads the hosts from it.
Queries are unchanged: `"findAll"`, or an object with `domain`, `identityKey`
and, for SHIP `topics`, for SLAP `service`, plus `limit`, `skip` and
`sortOrder` (which select stored records before the duplicates below are dropped). One advertisement is answered for each identity key, domain and
topic (or service): the newest stored. An advertisement whose transaction is
not stored on the node is left out. Pages and the cursor headers work as for
every lookup. Before v3.9.2 these two services answered `type: "freeform"`
with bare outpoints, which SDK clients could not read; `POST /overlay/query`
now answers them in its `output-list` form too.

`POST /submit` also accepts a SHIP advertisement in the TypeScript off-chain
framing: with `x-includes-off-chain-values: true`, the body is a Bitcoin varint
containing the BEEF byte length, followed by that BEEF and the off-chain values.
The earlier Anvil ordering remains accepted for compatibility.

When a declared topic's stored outputs have reached `overlay.topic_max_bytes`,
`POST /submit` and `POST /overlay/submit` refuse a submission to that topic with
507 and
`{"status":"error","code":"topic_storage_full","description":"Declared topic storage quota is full.","error":"Declared topic storage quota is full."}`.
Nothing already stored is changed. The submission can succeed once the topic is
under its quota again. The quota counts each transaction's BEEF once per topic
plus an allowance for every stored output's record and index entries (780
bytes plus 6 for each byte of the topic name). The allowance applies to outputs
stored by v3.10.2 or later: outputs stored before the upgrade are counted as
they always were, by their BEEF alone, so an upgrade does not refuse a topic that
was admitting. A fresh node counts every output. A rollback to v3.10.1 and back keeps this: v3.10.1 reads the counter as before, and this version recounts each declared topic from its stored records when it starts again (an output v3.10.1 rewrote is then counted without the allowance).

The built-in topics' admission (UHRP, KVStore, identity and MessageBox) runs
under the submit's deadline: a submit whose deadline passes while a transaction
with many outputs is still being checked ends with `504`, as for any other part
of the submit that the deadline cuts short.

For `tm_identity` admission refusals with reason `cert_signature`, see [Certificate field order](operator/overlay-migration.md#certificate-field-order).

Both submit routes use the same coded body for the v3.9.7 declared-topic
admission refusals. In a submit tagged with several topics, a refusal from any
one topic refuses the whole submit.

| HTTP | `code` | `description` | Retry-After |
|---|---|---|---|
| 422 | `topic_multiple_matches` | `Declared topic matched more than one output.` | — |
| 422 | `topic_tx_beef_too_large` | `Transaction BEEF exceeds the declared topic limit.` | — |
| 422 | `network_rejected` | `The network rejected the transaction.` | — |
| 422 | `network_double_spend` | `The network reported a double-spend attempt.` | — |
| 503 | `network_unconfirmed` | `Network acceptance could not be confirmed.` | `5` |

Each response is
`{"status":"error","code":"...","description":"...","error":"..."}`;
`error` repeats the fixed description. It never contains an ARC response body,
endpoint URL, or internal path.

### UHRP advertisements

The `tm_uhrp` topic admits canonical BRC-26 PushDrop advertisements only after
checking the five content fields, signature and identity-key linkage, HTTPS
location, content hash, expiry, and size. `ls_uhrp` accepts `uhrpUrl` in the
forms `uhrp:<base58>`, `uhrp://<base58>`, `web+uhrp:<base58>`,
`web+uhrp://<base58>`, `//<base58>`, or bare Base58Check; scheme matching is
case-insensitive.

The older unsigned form, an `OP_FALSE OP_RETURN "UHRP" <hash> [<url>] [<content-type>]`
output, is unspendable and carries no signature, so BRC-26 does not define it.
`tm_uhrp` still admits a new one by default (`overlay.uhrp_legacy_admit = true`),
exactly as v3.10.1 did, and every stored one keeps resolving through `ls_uhrp`. From
v3.10.2 each `200` answer from `POST /submit` or `POST /overlay/submit` that admitted
a legacy advert carries `X-Overlay-Notice: uhrp_legacy_deprecated`, so an app
still emitting the legacy form learns that v4 will refuse it. The header is listed in
`Access-Control-Expose-Headers` on that answer, so a browser app can read it. The
operator doctor row `overlay.uhrp_legacy` (always `ok`, never a warning, so it never
raises the alert webhook) carries `legacy_submits`, the number of such submits since
the node started, and says so in plain words while it is above zero. GASP and other
history are not counted; a submit a peer forwards counts like a direct one.

The default changes at the v4 freeze: v4 will refuse a new legacy advert unless an
operator sets the key to `true`. The v4 plan, not built in v3.10.2, is a cutoff by
height for history, so a legacy advert that GASP delivers is admitted only when its
verified merkle proof is at or below a fixed height.

An operator can set `overlay.uhrp_legacy_admit = false` now (restart to apply). That
is a per-node filter on direct submits only:

- the node refuses a new legacy advert from `POST /submit` or `POST /overlay/submit`;
  the STEAK answers `200` with an empty `outputsToAdmit` for the topic, as for any
  output the topic does not admit, and the answer carries
  `X-Overlay-Notice: uhrp_legacy_refused`;
- GASP still brings legacy adverts in from peers that admit them (a v3.10.1 node, or
  a node with the key `true`), because history delivered by GASP is never refused, so
  nodes can still differ in which legacy adverts they hold. That holds only for an
  advert that no submit delivered: a submit a peer forwards to this node is a current
  submit like a direct one. It counts when the key is `true` and is refused when it is
  `false`, and a refused one is recorded as applied, so GASP cannot bring it in
  later;
- a transaction refused under `false` is recorded as applied. It stays out of the
  index even if the key is later set to `true` or the same transaction arrives
  again by GASP, and a resubmit of it answers `200` with the same empty admission and
  no notice;
- nothing already stored is removed.

A canonical BRC-26 advert is not affected either way. Before rolling back past v3.10.2,
unset `overlay.uhrp_legacy_admit` (`anvil config unset`) or set it in the base TOML:
the settings overlay is strict, so an older release that does not know the key
ignores the whole `settings.toml`.

## Payment-channel core (v3.9.1+)

With `channels.enabled = true`, the node serves the `bsv-channel/v1`
protocol under `/.well-known/bsv-channel/v1/`. `GET terms` is public. BRC-31
authentication is mandatory for `POST open`, `POST fund`, `POST reissue`,
`POST close`, and `GET status/{channelId}`. For `open`, the authenticated
identity must equal `payerIdentityKey`; the other four routes accept only the
identity that opened the channel. Status returns the same `404 {"error":"unknown-channel"}` for a
different identity and an unknown ID. Fund and reissue instead preserve the
draft's byte-identical `402 {"error":"unknown-channel"}` response in both cases.

`open` accepts the seven fields in the payment-channel draft and returns the
node's `ALL|FORKID` refund signature before `fund` accepts the base64 Atomic
BEEF. A deposit remains `awaiting-confirmation` until its merkle proof verifies
against this node's headers. `reissue` accepts `channelId`, `depositBeef`, and
`depositVout` for a confirmed same-input twin. A `503
{"error":"temporarily-unavailable"}` from `reissue` can follow a commit that
became durable; after the node restarts, the same authenticated request for the
same twin output returns the stored refund signature again, until the channel
accepts an update, while a different twin is still refused. The same answer,
`200` with the stored `refundSig`, is given when `reissue` names the deposit
output the channel already holds, whether the original deposit from `fund` or
a twin already reissued, in `awaiting-confirmation` or `active` with no
accepted update; the draft would answer `reissue-refused` because the txid is
not new. This replay answer signs nothing and writes nothing.

Node admission policy extends the draft. An unfunded open expires after
`channels.open_expiry_seconds`; pending channels are limited per payer and
node-wide, and all non-terminal channels share `channels.max_channels`. A cap
refusal is `429 {"error":"too-many-channels"}`. Fund and reissue Atomic BEEFs
are bounded before the authenticated body is buffered and answer `413
{"error":"beef-too-large"}` when the configured `channels.max_beef_bytes` is
exceeded. `minDeposit` is at least `min_fee_sats + min_output_sats`; every
non-zero node output and payer change must meet `min_output_sats` (default 1
satoshi), while a full spend may omit the zero payer output. These authentication,
admission, expiry, body-cap, and output-minimum rules are deliberate node-policy
differences from the current draft.

### Paying a route with a channel (draft §6)

A route the node prices for itself (one node payee at the node's own price;
never a token-gated, passthrough or split route) offers the method in its
`402`: `x-bsv-sats` (the price), `x-bsv-channel-accept: 1` and
`x-bsv-channel-terms` (the terms URL, built from `node.public_url` or the
request origin). The method is listed in `/.well-known/x402` under
`payment_methods` as `bsv-channel/v1`, with a `payment_channel` object naming
the terms URL and the headers, and in `/.well-known/x402-info` under
`payment.channel`; neither appears while channels are off.

The payer resends the request with four headers: `x-bsv-channel` (the channel
id, 64 lowercase hex characters), `x-bsv-channel-seq` (the next sequence
number), `x-bsv-channel-amount` (the cumulative satoshis to the node, so the
debit is `amount - lastAmount`) and `x-bsv-channel-sig` (the payer's
`ALL|FORKID` signature over that split, lowercase hex). Numbers are decimal
digits with no sign, no leading zero, at most `2^53 - 1`. BRC-31 is not
required for the method itself. A request that carries channel headers and
another payment header (`X-Bsv-Payment`, `x-bsv-beef` or the removed
`X402-Proof`) is `400 double-payment` before any method runs.

The update is recorded before the route handler runs, and the answer carries
`x-bsv-channel-seq` (the accepted sequence) and `x-bsv-channel-balance` (the
credit left: `deposit - fee - amount`). A refused update is never debited and
never recorded; the refusal carries the draft's code in `x-bsv-channel-error`
and in a `{"error": code}` body, in this order: `malformed` 400,
`double-payment` 400, `unknown-channel` 402, `temporarily-unavailable` 503
(the record's last write is uncertain until restart, or the node's header tip is
older than `channels.stale_tip_minutes`: pay another way or retry later), `not-credited` 402 (the
deposit is not confirmed on this node's headers, or it left them), `closed`
402, `stale` 409 (the sequence or amount does not rise; the answer also carries
the node's `x-bsv-channel-seq` and `x-bsv-channel-amount`, so an identical
resend is refused, not served twice and not debited), `exceeds-deposit` 402,
`insufficient-payment` 402 (the debit is below the price), `terms-violation`
400 (a non-zero split output below `channels.min_output_sats`) and
`bad-signature` 402.

### Closing (draft §7)

The node closes on its own: once a channel has an accepted update, the close
is due at `refundLockTime - channels.close_margin_blocks`. At that height the
latest split, with the node's signature added, is broadcast; the same bytes go
out again at every new block until the close is seen in a block the node's
headers cover, and under six blocks to the lock an unconfirmed close is logged
as a warning each block. A channel with no accepted update is never closed by
the node: the payer's refund returns the deposit after the lock.

`POST /.well-known/bsv-channel/v1/close` (BRC-31, the identity that opened the
channel) is the cooperative close: `{"channelId","seq","closeSig"}`, where
`closeSig` is the payer's detached signature over the SHA-256 of the RFC 8785
document `{"channelId":"<id>","op":"close","protocol":"bsv-channel/v1","seq":N}`.
The node broadcasts the close before it answers `200
{"channelId","txid","state":"closing"}`. Refusals, in order: `malformed` 400,
`unknown-channel` 402 (another identity; the same bytes as fund and reissue),
`bad-signature` 402, `stale` 409 with `{"error":"stale","seq":<lastSeq>}`,
`nothing-to-close` 409 (no accepted update), `temporarily-unavailable` 503. A
replay of the close, or a close of a channel the node already closed, answers
the same `200` with the stored txid and state and broadcasts nothing new.

Early return: the same message with `returnSig` added,
`{"channelId","seq","closeSig","returnSig"}`, asks for the whole deposit back
before the lock. `returnSig` is the payer's `ALL|FORKID` signature (lowercase
hex, trailing `41`) over the zero-amount split: version 1, one input (the
deposit outpoint, sequence `0xffffffff`, nLockTime 0), one output of `deposit -
fee` to the payer's key. The node rebuilds that transaction from its own record
and verifies `returnSig` against the payer key; it never signs a transaction the
payer sent. The return is honoured when the channel has no accepted update (a funded channel still awaiting its deposit confirmation included), or
when the operator has marked it for return; otherwise the latest split closes
the channel. The answer is the §7.2 answer, `200
{"channelId","txid","state":"closing"}`.

### Operator view (admin API and CLI)

Operator-only (bearer token), metadata only: no key, signature, BEEF or close
bytes leaves the node through these routes, and the payer identity key is shown
to the operator alone.

- `GET /admin/channels?after=<id>&limit=<n>`: `{"channels":[...],"next":"<id>","total":N}`
  in channel-id order; default page 100, cap 500; `next` is set when more
  follow.
- `GET /admin/channels/{id}`: one channel: `channelId`, `payerIdentityKey`,
  `state`, `openedAt`, `depositTxid`, `depositVout`, `depositValue`, `fee`,
  `refundLockTime`, `confirmed`, `lastSeq`, `lastAmount`, `closeDueHeight`,
  `closeTxid`, `closeBroadcastHeight`, `returnMarked`, `earningsInserted`,
  `earningsRefused`, `writeUncertain`. `closeBroadcastHeight` is the estimated
  height at the last accepted close broadcast; it can be ahead of the real
  header tip while the tip is frozen. `earningsRefused` is set when the
  earnings wallet conclusively refused the close's node output; the scheduler
  tried once and does not retry, and the doctor row
  `channels.earnings_refused` counts such channels.
- `POST /admin/channels/{id}/close`: closes at the latest accepted split now
  (broadcast before the answer); `{"channelId","txid","state"}`.
- `POST /admin/channels/{id}/return`: marks an active or awaiting-confirmation channel so the payer's
  `returnSig` is honoured even after updates; answers the channel. The mark is
  irreversible in v3.9.1: there is no unmark route, and the scheduler does not
  close a marked channel at its due height (the payer's return, or the refund
  at the lock, settles it). `POST /admin/channels/{id}/close` still closes a
  marked channel at the latest accepted split now, so the node's earnings stay
  reachable to the operator.
- Errors: `404 {"error":"unknown-channel"}`, `400 malformed`, `409`
  `nothing-to-close` / `closed` / `not-credited` / `stale`, `503
  temporarily-unavailable`, `404 ERR_CHANNELS_DISABLED` while channels are off.

`anvil channels list [-after ID] [-limit N] [-json]`, `anvil channels show
<id> [-json]`, `anvil channels close <id>` and `anvil channels return <id>` call
these routes over loopback with the node's token. `GET /stats` adds a
`channels` object (counts and scheduler state) for the operator. `anvil doctor`
and `GET /admin/doctor` carry the `channels.*` rows of the doctor table below.

### BRC-105 recovery records (operator)

Operator-only. A BRC-105 payment the node accepted but has not yet inserted into
earnings leaves a recovery record; each scan tick retries it. These routes list
and delete such records. A record is metadata only here: no BEEF, no sealed
signing tuple and no payer detail is returned.

- `GET /admin/brc105/recovery`: `{"records":[{"id","txid","outputIndex","live","readable"}],"total":N}`.
  `live` is set while a running request owns the record; `readable` is false for
  a damaged file, whose `txid` is taken from its name.
- `DELETE /admin/brc105/recovery/{id}`: deletes one record that will not be
  inserted; `{"id","deleted":true}`. Deleting gives up the insertion of that
  payment into earnings. `409 ERR_BRC105_RECOVERY_LIVE` while a running request
  owns it, `404 ERR_BRC105_RECOVERY_UNKNOWN`, `400 ERR_BRC105_RECOVERY_ID`,
  `500 ERR_BRC105_RECOVERY_DELETE` when the file cannot be removed.
- The listing answers `500 ERR_BRC105_RECOVERY_LIST` when the records cannot be read.
- Both answer `404 ERR_BRC105_DISABLED` on a node that takes no BRC-105 payment,
  and answer the CORS preflight like the other admin routes.

`anvil brc105 recovery list [-json]` and `anvil brc105 recovery delete <id>
[-json]` call these routes over loopback with the node's token.

### Divergences from the draft, for the draft's reference

- Reissue replay (above): a `reissue` naming the deposit output the channel
  already holds answers `200` with the stored `refundSig` where the draft would
  answer `reissue-refused`.
- `terms-violation` is a node check the draft's §6.4 list does not have; it
  runs after `insufficient-payment` and before the signature. A refused paid
  request carries the code both in `x-bsv-channel-error` and in a
  `{"error": code}` body.
- Close replay: a repeated cooperative close, or one for a channel already
  closing or closed, answers the same `200` with the stored txid instead of
  an error.
- The JCS document for `closeSig` is the fixed string above: the members are
  already in sorted order and the values are a lowercase-hex string, two fixed
  strings and an integer, so no general canonicalizer is needed; a `seq` above
  `2^53 - 1` is `malformed`.
- Early return (the draft's open question 2) takes the shape above: the §7.2
  message with a `returnSig` over the zero-amount split, honoured without an
  accepted update or with the operator's mark.
- The node never refunds a fee: a payment buys one attempt at the route.

## Operator side-cars

Configured service endpoints are mounted below `/svc/<name>/`. The registry
controls their allowed methods, BRC-31 authentication and payment offers.
The [side-car guide](operator/sidecars.md) defines the signed request and
receipt, local event and control calls, decision bindings and error codes.

| Operator route | Request and response |
| --- | --- |
| `GET /admin/sidecars` | Returns `{"sidecars":[...]}` with registration settings and health. Local upstream details and secrets are omitted. |
| `POST /admin/sidecars` | Adds an entry from a single JSON object. |
| `PUT /admin/sidecars/{name}` | Replaces the entry from a single JSON object whose name matches the route. |
| `DELETE /admin/sidecars/{name}` | Removes the entry. |

A write accepts up to 1 MiB. A completed write returns 200 with
`{"name":"<name>"}`. A committed write that still needs credential or
saved-binding reconciliation returns 202 with the name, `status:
"repair_pending"` and code `ERR_SIDECAR_REPAIR_PENDING`. The daemon retries
repair. A storage rejection before commit returns 503
`ERR_SIDECAR_WRITE_REJECTED`. A concurrent hand edit returns 409
`ERR_SIDECAR_REGISTRY_CONFLICT`. Re-read the registry before retrying.
Invalid entries return 400 with an operator-safe reason.

`GET /admin/node` includes side-car diagnostics when available and
`GET /admin/doctor` adds `sidecar.<name>` rows for configured services.
Open, listed nodes can publish advertised entries in the public manifest,
healthy heartbeats and the opt-in mesh view. Payment-ready advertised
services can also appear in the x402 directory. Closed or unlisted nodes
omit their service entries from these discovery surfaces.

## Storage host

When `[storage] enabled` is on, the node serves the canonical public storage
routes `POST /quote`, `POST /upload`, `PUT /put`, `GET /find`, `GET /list`,
`POST /renew`, and `GET /cdn/{objectID}`, in the shapes the reference storage
client library sends and reads. Upload, find, list, and renew use BRC-31.

With `storage.draining = true`, quote answers 200 with
`ERR_STORAGE_DRAINING`; upload, the admin upload and pull routes, and renew
answer 403 with that code. Existing `PUT /put` reservations and all reads
continue. The public service entry then has `enabled: false` and
`state: "draining"`; every service entry includes additive `state` (`on`,
`draining`, or `off`). `GET /admin/storage` also reports `draining`,
`draining_reason`, `file_count`, and `last_expiry`. Its optional `allow`
field reports the storage access mode when it differs from the default `open`.

`storage.allow` uses the same access rules as `relay.allow`, with its own
`storage.allowed_identities` list of compressed public keys in hex. When `storage.allow = "listed"` and that list is empty,
discovery omits `POST /upload` and `POST /renew` because there are no
customer identities that can pay for those routes.
`open` (default) admits any BRC-31 identity, `operator` admits only the
operator and `listed` admits the operator and the listed identities. An
authenticated caller outside the policy gets 403 `ERR_STORAGE_NOT_ALLOWED`
on `/upload` and `/renew` before payment or reservation. `POST /quote`
remains public.

### Pricing and payment (v3.9.1+)

The price is `storage.price_per_gb_month_sats`: satoshis per gigabyte (10^9
bytes) per 30-day month (43,200 minutes), charged as bytes × minutes, rounded
up, and never under the advert floor (the availability advert's mining fee at
the wallet's default rate plus its one-satoshi output). The configured price
is shown by `GET /admin/storage`, `anvil storage status` and the public
service listing's `storage` entry (`price_per_gb_month_sats`).

- `POST /quote` (no authentication) answers the exact price `/upload` will
  charge for `fileSize` bytes held `retentionPeriod` minutes.
- `POST /upload` (BRC-31) is paid with the node's BRC-105 exchange: an unpaid
  request receives `402 ERR_PAYMENT_REQUIRED` with the BRC-105 challenge
  naming the quoted price (the stock client library pays it on the retry); a
  payment that does not cover the price, or that the node wallet refuses, is
  `400 ERR_PAYMENT_FAILED` and reserves nothing. A node that is priced but
  cannot take payment answers `503 ERR_STORAGE_PAYMENT_UNAVAILABLE`. The
  accepted payment buys one upload authorization; it is not refunded if the
  `PUT /put` never comes or fails, and a paid `/upload` whose space reservation
  then fails for capacity (concurrent uploads passed the size check first) is
  refused with `507 ERR_STORAGE_FULL` and its payment kept. An optional
  `sha256` string pins the upload to 64 hexadecimal digits. Omit it or send
  an empty string for an unpinned upload. An invalid pin returns
  `400 ERR_INVALID_HASH`. A blocklisted pin returns `403 ERR_HASH_BLOCKED`
  before payment.
- `PUT /put` is not priced: it is authorized by the `/upload` answer (the
  signed URL and its space reservation, which lasts
  `storage.upload_window_minutes`). A body that differs from the pinned hash
  returns `400 ERR_HASH_MISMATCH`. The same reservation can accept a correct
  retry within its window.
- `POST /renew` (BRC-31) extends only the caller's own uploads and is paid the
  same way, for the file's size × the added minutes. The answer carries the
  previous and the new expiry. A node that does not list its files (no UHRP
  adverts; `GET /admin/storage` `listing: false`, see
  [Listing files](operator/storage.md#listing-files)) extends a file it never
  advertised the same way with no advert. A file that still has advert state
  from when the node listed (a current or pending advert, a renewal in flight
  or an unanswered renewal) is refused there before any payment challenge
  with `409 ERR_RENEWAL_NEEDS_LISTING` ("This file was listed; renew it after
  the node lists files again."), for the operator too; only the retry that a
  lost renewal's answer is kept for is still answered. The file renews again
  once the node lists. `listing` needs an installable advertiser: a node
  wallet, `overlay.enabled` and an HTTPS `node.public_url`. Without one,
  `listing` is false; `POST /upload` and the admin upload then answer 503
  `ERR_INTERNAL_UPLOAD`, the admin pull 503 `ERR_INTERNAL` and `POST /renew`
  503 `ERR_INTERNAL_RENEW` (a file with no recorded advert gets
  `404 ERR_OLD_ADVERTISEMENT_NOT_FOUND` first on a node that lists).
- `GET /find`, `GET /list` and `GET /cdn/{objectID}` are free.
- On a node with no wallet, the BRC-31 handshake (`POST /.well-known/auth`)
  and the routes behind it (`POST /upload`, `POST /renew`, `GET /find`,
  `GET /list`) cannot authenticate callers. They still answer the CORS
  preflight and every request carries CORS headers. The handshake answers
  `503 ERR_BRC31_UNAVAILABLE` with storage on and with storage off. The four
  storage requests answer `503 ERR_BRC31_UNAVAILABLE` with storage on and
  `404 ERR_STORAGE_DISABLED` with storage off. They share the rate limit of
  the same routes on a node with a wallet. The service listing's `storage`
  entry names `upload` and `renew` only when the node mounts them (it has a
  wallet) and storage is not draining, and `quote` only when storage is not
  draining. It names `find` and `list` whenever the node has a wallet, so a
  wallet node that is draining still lists `download`, `find` and `list`. A
  listed route is mounted, not necessarily ready: a node with no public URL,
  for example, answers `POST /upload` with `503 ERR_INTERNAL_UPLOAD`.
  `/.well-known/x402` lists `POST /upload` and `POST /renew` only under the
  same mount condition, only when storage is priced and not draining, and
  only when the node can take its own payment for them (a node payee, with
  earnings on and its payment-script store present). (Before, these
  paths were a bare 404 with no CORS headers, which a browser reports as a
  blocked request.)
- A `PUT /put` upload, and a `GET /cdn/{objectID}` download, may run longer than
  the listener's write timeout (10 minutes on the gateway's TLS listener; the
  plain API listener has none). A download extends its own write deadline by 30
  seconds before each write, as before. Two different times bound an upload.
  The retention cutoff is when the reservation stops accepting the file: its
  expiry plus one upload window, or the signed URL's `expiry` if that is
  sooner. Both expiry checks run when the body is in and again at the commit,
  and a file that fails either is refused with `410 ERR_UPLOAD_EXPIRED`,
  however long the socket stays open. The socket read deadline, the
  reservation's expiry plus one upload window, only bounds how long the body
  may take to arrive; it does not mean an upload is accepted up to that time.
  While the body arrives the write deadline is only ever moved later than the
  listener's own: on the gateway it is the later of 10 minutes from now and
  that read deadline plus 30 seconds; on a listener with no write timeout none
  is set. From the moment the handler observes the end of the body (the read
  that returns end-of-file) until the advert returns, the write deadline is
  cleared: the file's sync, the commit, the paid-result record and the advert
  run with no stream timer, so on HTTP/2 the stream's own timer cannot reset
  the stream. Then the write deadline is set again to 30 seconds from that
  moment; that step covers any cleanup before the answer (a refused file's
  removal, logging) and the answer's delivery. The advert after a committed
  upload runs on a context the node owns, which ends after 2 minutes, so a
  client that disconnects does not cancel it. A stored file is kept when its
  advert is cut by that context, or when the wallet's answer is uncertain:
  after a wallet error the node first looks for the advert output in its
  wallet and adopts one it finds, and keeps the file if that lookup fails.
  The file is removed only when the advert cannot be made while the call is
  live: the node cannot mint at all (no public URL), the wallet refuses the
  advert key, or its CreateAction fails and the lookup then finds no output.
  A kept file is left to the node's advert reconciliation, a retry that can
  itself fail: a node whose wallet keeps refusing the advert keeps the file
  stored, unadvertised, until it expires. Within that interval a slow commit
  or a slow advert still gets its answer (the `200`, or its coded error) over
  HTTP/2 and over HTTP/1.1. A slow upload over HTTP/2 holds its stream for as
  long as the body may take, as over HTTP/1.1, and each such upload needs its
  own reservation. There is no minimum body rate on `PUT /put`.

If the reply to a paid `POST /upload` or `POST /renew` is lost, resend the
same transaction and payment identifiers with the same method, path, exact
body bytes and BRC-31 identity. Direct payments can use either hex or base64.
BRC-105 JSON can be re-serialized with the same derivation prefix and suffix.
Keep the same sender, nonce, timestamp and output index for BRC-121.
While storage still accepts writes and the request passes current admission
and blocklist checks, the node returns the stored success with its original
payment receipt, upload link or renewal expiry at no extra charge. The reply
window ends at the original reservation expiry for `/upload` and lasts one
hour for `/renew`. An unused upload reservation survives restart with its
original expiry and hash pin. A used reservation stays retired even if its
reply is replayed. If the stored result is absent or expired, normal payment
and storage checks apply.

A matching BRC-105 storage retry with the same raw query receives 409
`ERR_PAYMENT_OUTCOME_UNCERTAIN` with `Retry-After` while the original is tracked
and its reply window and derivation prefix are live. Retry the same request with
the same payment after that interval. If the 4,096-entry tracker was full when
the original settled, or if its reply window or prefix has expired, the usual
payment and storage checks apply. A `/renew` retry can receive 503
`ERR_STORAGE_BUSY` with `Retry-After` while the original holds the advertisement
lock.

When payment settlement was interrupted before the handler ran, the identical
payment retry can claim the original attempt once when the node confirms
settlement. While recovery remains pending, reuse the payment and honor any
`Retry-After`. BRC-105, BRC-121 and direct payments have their own recovery
refusals and eligibility rules. An already-used payment without a recoverable
attempt or retained success receives the normal used-payment refusal. See
[payment recovery and result replay](PAYMENTS.md#replaying-a-paid-result) and
[large BRC-105 payments](PAYMENTS.md#large-brc-105-payments).

The operator (an operator identity, or the admin token on
`POST /admin/storage/upload`) is never charged and never challenged; the node
pays those adverts itself.

At a price of `0`, admitted callers upload and renew free and the node pays
every advert. The node still records the BRC-31 identity as the uploader.
`anvil doctor` notes the setting as `storage.price_zero`.

A renewal the node had to finish on its own (the process stopped between the
wallet's renewal action and the answer; the retry pass completed it) is handed
to its caller once: the same caller's next `/renew` of that object for the same
term, within 24 hours, answers with that recovered renewal's previous and new
expiry. Any other `/renew` of the object (another term, another caller, or
after the 24 hours) is priced as a new renewal and extends from the current
expiry. This is storage's wallet-action recovery. Payment is taken before
the renewal handler runs, so a fresh payment can still be charged for a
request whose handler returns the recovered expiry. Use the original payment
and request to replay a retained paid result.

A renewal that arrives after a lost wallet result and before the retry pass
adopts the successor (at most the retry interval, about a minute) is answered
with the lost renewal only if it is the request that renewal was made for (the
same caller, the same term). Any other renewal in that window is a real one:
the node adopts the lost successor, keeps it marked for its own retry, and
extends from its expiry by the term asked.

Two renewal refusals come before any payment and are retryable. While the
object's advertisement is being processed (another renewal, or the node's own
retry pass) and stays so for about two seconds, `/renew` answers 503
`ERR_STORAGE_BUSY` with `Retry-After: 1`. While an earlier renewal of the
object is waiting to be admitted (its overlay submit failed; the node retries
about once a minute) `/renew` answers 503 `ERR_RENEWAL_PENDING` with
`Retry-After: 60`, not 404. Neither is charged. On a node that does not list,
a renewal of a file with advert state from when it listed is refused before
any payment with 409 `ERR_RENEWAL_NEEDS_LISTING`, which is not retryable until
the node lists again.

Storage administration is operator-only. `POST /admin/storage/delete` accepts
`{"target":"objectID-or-uhrp-url"}`. It durably hides the object before it
spends the current or pending availability advert and removes the bytes.
`GET /admin/storage/blocklist` lists blocked SHA-256 values;
`POST /admin/storage/blocklist` accepts `{"sha256":"hex","delete":bool}`;
`DELETE /admin/storage/blocklist/{sha256}` unblocks one value. A blocked hash
is refused by customer PUT after hashing and by operator upload or pull before
source bytes are read, with `ERR_HASH_BLOCKED`.

`POST /admin/storage/pull` accepts
`{"sourceURL":"https://...","sha256":"hex","retentionPeriod":minutes}`.
The source goes through the public-address-only network client, must be HTTPS,
and may not redirect. The response size is reserved before its body is read,
is capped by `storage.max_object_bytes`, and its bytes must match the declared
SHA-256 before the object is committed and advertised.

### Input history (BRC-64) and needed inputs

A declared topic opts into BRC-64 history with `admission.spent_inputs = "retain"`:
the spent topical inputs are returned as `coinsToRetain` and stay queryable;
`"remove"` (the default) returns them as `coinsRemoved`. Compiled-in topics
forward both lists from their topic logic.

Divergence: `IdentifyNeededInputs` always answers an empty list, for compiled-in
and declared topics. The canonical engines call it only while syncing a
transaction a topic did not admit, to ask the peer for extra ancestors
(optional in the TypeScript `TopicManager`; the stock discovery topics also
return none). Declared rules judge one transaction at a time and cannot name
extra ancestors, so a topic that needs ancestor transactions to admit must
receive them in the submitted BEEF.

## Wallet Endpoints (operator only)

All wallet endpoints require the `Authorization: Bearer <token>` header.

| Endpoint | Method | Description |
|----------|--------|-------------|
| `/wallet/summary` | GET | Counts only: fundable default sats, other basket balances, unfundable default outputs, transaction counts, and reconciler state |
| `/wallet/outputs` | GET | List wallet UTXOs |
| `/wallet/send` | POST | Send BSV to an address |
| `/wallet/invoice` | POST | Create a payment invoice |
| `/wallet/invoice/{id}` | GET | Get a payment invoice and its wallet payment status |
| `/wallet/scan` | POST | Scan wallet addresses or a specific address |
| `/wallet/internalize` | POST | Import a BEEF transaction |
| `/wallet/create-action` | POST | Low-level BRC-101 action creation |
| `/wallet/sign-action` | POST | Low-level BRC-101 action signing |

New invoices use the node's BRC-42 receiving key. Scanning imports their
payments into the earnings basket, where the operator can withdraw them.
`GET /wallet/invoice/{id}` returns `id`, `address`, `description` and `paid`.
`paid` is true when the wallet currently lists a matching output for the
invoice. It can become false after the earnings are withdrawn. Keep payment
receipts separately. For a matching wallet output the response also includes
`txid` and `amount` in satoshis.
Invoices created with the old derivation also return `"legacy": true` and a
`warning`. Their address is shown for historical reference. Move any funds
at those addresses and use a new invoice for future payments.

An automatic wallet scan pass stops at the first address whose UTXO listing
fails. After a failed pass, use `POST /wallet/scan` with
`{"address":"<invoice address>"}` to scan a specific invoice address.

An action created through `/wallet/create-action` with `signAndProcess: false` is
held unsigned until `/wallet/sign-action` signs it. Sign it within 24 hours and
before the node restarts: the node keeps the pending-sign state in memory for 24
hours, and at a restart it aborts every unsigned action (its own and yours) and
releases the outputs they reserved, so a signature sent after a restart finds
no action. Until then the reserved outputs stay reserved. The label
`anvil-node-action` is reserved for the node's own actions: `/wallet/create-action`
answers 400 to a request that carries it.

`GET /wallet/summary` names no transaction, outpoint, address or script. Its
bounded, paged balance reads answer:

```json
{
  "balances": {"default": 0, "earnings": 0, "bond": 0, "uhrp advertisements": 0},
  "transactions": {"completed": 0, "unproven": 0, "sending": 0, "failed": 0},
  "reconcile": {"enabled": true, "settled": true, "backlog": 0, "stranded": 0},
  "repair_active": false,
  "unfundable": {"count": 0, "satoshis": 0}
}
```

The `default` balance is the unsigned sats present in the toolbox's fundable
index; the other balances are storage-spendable outputs of each basket the node
wallet uses (an app may create other baskets through the BRC-100 routes).
`unfundable` counts storage-spendable default outputs absent from that index.
If a basket is named in `partial`, its reported sats are a lower bound.
`transactions` counts the wallet's transactions by their wallet status.
`reconcile` is the wallet reconciler's published counts (more fields than shown).
`passes_completed` counts every pass, from 0 at the node's start or, after a
restart that restores the settled state saved on disk, from the count that state
held; from v3.10.3 `repair_passes` counts the passes since the repair last
became active (0 while it is not).
From v3.10.2 it also carries `backfill_terminal` (failed transactions repair holds
as terminal and skips), and `outstanding` and `backfill_outstanding` (`backlog`
and `backfill_backlog` without those: the transactions still to examine); see
[settings](operator/settings.md), wallet reconciler keys. Whenever the wallet
reconciler is enabled, settled or not, the `/admin/doctor` row `wallet.balance`
carries the same two figures as `repair_outstanding` (`outstanding`) and
`repair_terminal` (`backfill_terminal`), also when the row warns that the
balance is unavailable (then without `satoshis`); a settled wallet shows
`repair_outstanding` 0.
While `repair_active` is true the wallet is not yet known to agree with the chain,
so a balance may still include funds that cannot be spent.

## Operator admin API (v3.8.0+)

`/admin/` is for node administration. It accepts an operator token or BRC-31
identity listed in `api.operator_keys`.

| Routes | Methods |
|---|---|
| `/admin/node`, `/admin/settings`, `/admin/adverts`, `/admin/topics`, `/admin/sites`, `/admin/sites/{entry}/scope`, `/admin/sites/{entry}/dns`, `/admin/peers`, `/admin/upgrade`, `/admin/doctor`, `/admin/boxes`, `/admin/push`, `/admin/ohttp`, `/admin/channels`, `/admin/channels/{id}`, `/admin/brc105/recovery` | GET |
| `/admin/settings` | PATCH |
| `/admin/restart`, `/admin/adverts/revoke`, `/admin/sites`, `/admin/peers`, `/admin/tx`, `/admin/boxes/suspend`, `/admin/boxes/resume`, `/admin/push/remove`, `/admin/alerts/test`, `/admin/wallet/withdraw`, `/admin/ohttp/rotate`, `/admin/channels/{id}/close`, `/admin/channels/{id}/return`, `/admin/wallet/deposit` | POST |
| `/admin/topics/{manager}`, `/admin/sites/{entry}`, `/admin/sites/{entry}/pin`, `/admin/sites/{entry}/scope-limits`, `/admin/peers`, `/admin/peers/{identity}` | DELETE |
| `/admin/topics/{manager}`, `/admin/sites/{entry}/pin`, `/admin/sites/{entry}/scope-limits` | PUT |
| `/admin/tx/{txid}` | GET, PUT |
| `/admin/tx` | GET, POST |
| `/admin/storage`, `/admin/storage/files`, `/admin/storage/blocklist` | GET |
| `/admin/storage/upload`, `/admin/storage/delete`, `/admin/storage/blocklist`, `/admin/storage/pull` | POST |
| `/admin/storage/blocklist/{sha256}`, `/admin/brc105/recovery/{id}` | DELETE |

See [Admin API](operator/admin-api.md) for authentication, request bodies,
responses, limits, transaction-folder semantics, and CLI parity.
`PUT /admin/topics/{manager}` refusals have `code` and `message`; a grammar
refusal also has `location`, a bounded grammar path such as
`admission.rules[0].captures[0].type`, never a file path or declaration value.
`GET /admin/topics` exposes `mode` when specified and `ship_advertisable`
for each declared manager in the active and on-disk entries.
`ship_advertisable` describes name eligibility under the SHIP/SLAP admission
grammar in `go-overlay-discovery-services` v0.3.4
(`pkg/shared/admittance.go`, `pkg/utils/validation.go`). Anvil skips ads
outside that grammar and refuses those names in `overlay.publish_topics`.
Anvil caps declared manager and service names at 235 bytes to fit the
declaration's atomic-write filename.
A topic with a manager name outside the canonical SHIP/SLAP discovery grammar
syncs only in `[overlay] named_peers` mode, which pulls each hosted topic from
each named peer. In SHIP discovery and mesh scope the node finds peers through
SHIP records. No SHIP records can exist for this name, so the node gets no sync
peers for it and serves only outputs submitted directly to it.
Public GASP listing uses the public-origin index and does not scan protected
records.
The `withheld_sends` counters count per-item privacy refusals only; items that a
public index never contains, and family-level refusals before items are loaded,
are not counted.

### `GET /admin/node`

`restart_pending` means a restart is underway. `restart_needed_keys` lists
settings saved and waiting for a restart. It contains only sorted key names for
settings with `applies: "restart"` whose effective saved values (the settings
overlay layered over the base TOML) differ from the daemon's boot values. The
field is omitted when the list is empty. Restarting with the saved configuration
clears the list, and restoring a setting to its boot value removes that key.

`restart_scheduled_at` (RFC 3339, UTC) appears next to `restart_needed_keys`
only while the node will restart itself to apply them: `node.settings_restart_hour`
is set and `restart_needed_keys` is not empty. It is the start of the next
configured UTC hour: while that hour is under way it is that hour's start, and
once today's self-restart has run, or the hour has passed, it is the same hour
tomorrow. It is absent otherwise, so the answer is unchanged on a node that does
not use the setting, and it never appears on the public `/status`. The
self-restart restarts the daemon only and never reboots the machine; see
[Settings and timing](operator/admin-api.md#settings-and-timing). `anvil info
--json` carries the same field, and `GET /admin/doctor` carries it in the
`config.restart_scheduled` row.

### `POST /admin/wallet/deposit`

Available from v3.10.2. Older nodes answer 404. Send a BRC-100
`InternalizeActionArgs` JSON body. Encode `tx` as a numeric array of Atomic
BEEF bytes, with at most 4,194,304 decoded bytes and a 20 MiB request limit.
Include at least one selected output in `outputs`. Each entry specifies an
`outputIndex` explicitly as a non-null integer, the `"wallet payment"` protocol,
and a `paymentRemittance` with canonical base64 strings for `derivationPrefix`
and `derivationSuffix` and the hex
`senderIdentityKey`. Anvil uses a fixed wallet description and label.

For BRC-29, the sender derives the P2PKH payment using the node wallet's
identity public key as counterparty. The protocol is `[2,"3241645161d8"]`
and the key ID joins the base64 prefix and suffix with one space. Anvil checks
the selected outputs and SPV evidence, submits the transaction through its
broadcasters, then credits the wallet's `default` basket after confirmed
acceptance. A duplicate succeeds when the walk confirms the transaction is
on the network or mined. An unresolved broadcast returns 503
`ERR_DEPOSIT_UNAVAILABLE` without credit. An unmined payment can carry its
parents in Atomic BEEF.

A success returns `200 {"txid":"…","satoshis":N,"default_balance":M}`.
After a lost reply, send the same transaction, selected outputs and
remittances again. Anvil checks the selection against its durable deposit
record and re-checks the selected payment outputs across baskets for the
current wallet identity, including spent outputs. If the rows match and the
action is still successful, Anvil returns the sum of the selected outputs,
the txid and the current spendable `default_balance`. A failed or aborted
action returns 422 `ERR_DEPOSIT_REJECTED`. Changed selections, missing or
inconsistent wallet rows, and outputs converted to basket insertions return
409 `ERR_DEPOSIT_CONFLICT`. A corrupt recorded amount returns 503
`ERR_DEPOSIT_UNAVAILABLE`.

Anvil retains the latest 4,096 deposit records. A recorded txid never runs
wallet internalization again. Without a record, Anvil runs validation,
broadcast and wallet internalization only if all selected outpoints are absent
from the current wallet. An existing selected outpoint returns 409.

If a deposit's parent is later double-spent, storage does not automatically
replace an advert it already built on that deposit.

| Status | `error` | Meaning |
|---|---|---|
| 400 | `ERR_DEPOSIT_INVALID` | Invalid request, including a base64 `tx`, missing remittance, or invalid output index |
| 400 | `ERR_DEPOSIT_NOT_PAYMENT` | An output requests a protocol other than wallet payment or includes basket insertion instructions |
| 413 | `ERR_DEPOSIT_TOO_LARGE` | Decoded transaction or JSON body exceeds its limit |
| 422 | `ERR_DEPOSIT_NOT_TO_NODE` | An output does not match the node wallet's derived P2PKH script |
| 422 | `ERR_DEPOSIT_SPV_INVALID` | The BEEF failed SPV validation |
| 422 | `ERR_DEPOSIT_REJECTED` | The broadcaster walk returned a definite refusal or the recorded wallet action failed or was aborted |
| 409 | `ERR_DEPOSIT_CONFLICT` | The request or current wallet disagrees with a recorded deposit, or a selected outpoint already exists in the current wallet without a deposit record |
| 503 | `ERR_DEPOSIT_UNAVAILABLE` | Broadcast acceptance is unresolved, wallet processing could not finish, or the deposit record is corrupt |
| 503 | `wallet unavailable` | The node has no wallet |

**BRC-29 parity vector (test-only keys).**

| Input or result | Value |
|---|---|
| Node root private key (hex) | `0000000000000000000000000000000000000000000000000000000000000001` |
| Sender root private key (hex) | `0000000000000000000000000000000000000000000000000000000000000002` |
| Derivation prefix (base64 of `deposit-prefix`) | `ZGVwb3NpdC1wcmVmaXg=` |
| Derivation suffix (base64 of `deposit-suffix`) | `ZGVwb3NpdC1zdWZmaXg=` |
| Expected P2PKH locking script (hex) | `76a914e48eb1856a0bb4c405aa63647a1b78e7d2672ee688ac` |

### `GET /admin/upgrade`

Returns the node's desired automatic-update policy and the latest root
observation. When present, `observed` retains `outcome` and can include the
following fields.

| Field | Meaning |
|---|---|
| `observed.result` | Precise result. One of `waiting_delay`, `waiting`, `backing_off`, `held_major`, `skipped`, `failed`, `needs_attention`, `installed`, `up_to_date`, or `off`. |
| `observed.eligible_at` | RFC3339 release eligibility time, when known. |
| `observed.message` | A fixed explanation of the result. |

These fields are optional for compatibility with earlier observations.
The same details appear in `anvil upgrade auto status --json`.

The endpoint also returns `advice` when root observed a newer release and the
installing marker is present or unreadable.

### `GET /admin/doctor` structured report (v3.9.0+)

Operators can read unresolved index failures with `GET /admin/doctor/overlay-completion`.
When the overlay engine is running and completion abandonment counters are unavailable,
`overlay.index_completion_abandoned` warns with `index_completion_abandonment_unreadable` and omits both counts.
The row's `legacy_without_beef` field counts older topic and transaction pairs kept without their transaction data.
Lookup answers already omit those records. No action is needed. The row's status depends on the active abandonment `count`.
The row uses `damaged_declared_record` for a damaged declared lookup row,
`damaged_primary` for other terminal damage to stored completion data, and
`bookkeeping_reset` when an unrecoverable counter was reset. When several
classes are active, bookkeeping resets take precedence, followed by damaged
declared lookup rows. The report gives the active count and a fixed
summary. Individual dispositions are available through the operator repair route.
`POST /admin/doctor/overlay-completion` runs one repair pass and returns HTTP
204. If a pass is already running, it returns HTTP 503 with code
`overlay_completion_repair_busy`. `anvil doctor --yes` runs the pass and then
reads the `abandoned` list.
Entries contain `Topic`, `Txid`, `error_class`, and, when known, `vout` and
`service`. The doctor report and public status warning count unresolved entries.

The authenticated doctor route preserves the existing `checks`,
`config_warnings`, and `runtime_warnings` fields and adds a structured report:

```json
{
  "healthy": true,
  "checks": [],
  "config_warnings": [],
  "runtime_warnings": [],
  "generated_at": "2026-12-02T12:00:00Z",
  "results": [
    {
      "section": "gateway",
      "id": "gateway.certificate",
      "status": "ok",
      "summary": "check passed",
      "fields": {"host": "a.example", "present": true, "not_after": "2027-01-01T00:00:00Z"}
    }
  ]
}
```

`healthy` is true exactly when no result is `fail` and no `warn` result mirrors
a registered subsystem check. Other `warn`, `skipped`, and `root-only` results
stay visible without making the report unhealthy. Results are sorted by
`section`, `id`, and then their item field.
Per-host and per-item checks repeat the stable ID and identify the item in
`fields`. Fields are the closed, typed allowlist below; absent fields are not
serialized. Structured result summaries and fields never include secrets,
fingerprints, absolute paths, configured command lines, response bodies, raw errors, or
URLs containing userinfo or a query string. The legacy `checks`,
`config_warnings`, and `runtime_warnings` fields are unchanged from v3.8.0 and
can include the operator's configured paths.

`code` is omitted for an ordinary observation. A skipped result has exactly one
of `not_applicable`, `not_configured`, or `unavailable`. `timeout` identifies a
bounded observer that exhausted the report budget. If a collector supplies a
field outside its ID's schema, the entire observation is replaced by a `warn`
row with `code: "invalid_result"` and no fields. If a summary or field contains
a configured secret (including its common hex, base64, URL, or SHA-256
encoding), the entire observation is replaced the same way with
`code: "redacted"`. Summaries are selected from fixed wording. The latest
release check can include Anvil's manual upgrade command or the observed
eligibility timestamp. Raw collector, response, error, and configuration text
is never serialized.

Field types are closed per ID. `present`, `enabled`, `accepted`, `configured`,
`bound`, `compliant`, `matches_daemon`, and `stale` are booleans. Counts,
heights, seconds, satoshis, byte sizes, and `omitted_count` are non-negative
integers; `used_percent` is a non-negative JSON number. `host` is a normalized
DNS name or address, while `seed` and `bsv.peer.host` contain only a normalized
host and optional port (never a scheme, userinfo, path, query, or fragment).
`a` and `aaaa` are arrays of normalized IP-address strings. `not_after` is an
RFC 3339 UTC string. `matches_api_host` is the only nullable field. The enums
are: `path_kind = data_dir|tx_folder`, `content.serving.mode = all|scoped|off`,
`gateway.mode.mode = standard|gateway`, `gateway.content_scope.mode = site|any`,
and `last_renewal_error` is the closed table below. Other string fields are
bounded labels.

`mesh.peer_silence` (v3.10.2) exists only while `ops.watch_peers` lists at least
one mesh peer identity key (compressed public key, hex). It is `ok` while no
watched peer is silent and `warn` while one or more is: a watched peer is silent
when this node has had no live mesh connection with it, and has received no
frame from it, for longer than `ops.peer_silence_after` (default `15m`, accepted
`2m` to `24h`). The clock starts at the later of the moment the last connection
with that peer ended and this node's own start, so no peer is silent within the
limit of a restart; the times are kept in memory only. This node's own key in
the list is never watched and is not counted, so one list can be pasted on every
server; a list holding only this node's key gives no row. A watched key must be
a direct mesh peer of this node: a key reachable only through other nodes, or
kept out by `mesh.max_peers` or a closed mesh, warns once the limit passes. A
peer whose box dies behind a half-open connection reads as live until the
transport drops that connection. With a list set and no mesh running the row is
`skipped` with code `not_applicable`. The list holds at most 64 keys. Its fields
are `watched` (count), `silent` (count) and, only on a `warn`, `silent_peers`
(the silent peers' identity keys, sorted, as an array of lowercase hex strings).
It is on the operator report only:
a side-car scoped call, every public route and the public mesh views never carry
it or the watch list. Both keys apply after a restart.

`overlay.stored_beef` (v3.10.2) is `ok` while no read since the node started
has found a stored BEEF record it could not decode, and `warn` with `count`
(distinct records, up to 4096) once one has. A record it flags is skipped from
lookup answers or fails a GASP read, so storage can look healthy while its
outputs are missing. The count resets at restart, holds no txid or content, and
the row is `skipped` (`not_applicable`) when the overlay store is not running.
The row only counts records that a read has met since the node started. A
corrupt record nothing has read stays invisible, so an `ok` row does not say
that every stored BEEF record decodes.

`overlay.uhrp_legacy` (v3.10.2) is operator-only and always `ok`: it never warns
or fails, so it does not raise the alert webhook. Its field `legacy_submits` counts
the submits since the node started (not GASP or history) that admitted a legacy
UHRP advert, and its summary says "an app still sends legacy UHRP adverts; they
will be refused from v4" while the count is above zero. A submit a peer forwards
counts like a direct one. The row is `skipped`
(`not_applicable`) when the overlay is off.

Applicability is also closed: gateway-only rows (all `gateway.*` except
`gateway.enabled` and `gateway.mode`, plus `dns.resolution`) are `not_applicable`
on a standard node; `ohttp.key_unreadable` is `not_applicable` when OHTTP is
disabled; wallet rows and the `wallet`/`invoices` directory rows are
`not_applicable` when no wallet runs; payment rows are `not_configured` when no
route is priced; member-sync rows are `not_applicable` without named peers;
the three scoped-content detail rows are `not_applicable` outside `scoped`
mode; and per-host/per-peer rows are `not_configured` when they have no item.
An applicable observer that is absent is `unavailable`, never a manufactured
warning or success. Root-owned rows remain `root-only` without an authenticated
root observation.

Root observation (v3.10.2). Root's doctor timer (`anvil_doctor_observe.timer`,
every 15 minutes) runs `anvil doctor --write-root-observation`, which writes one
file per node unit in `/run/anvil_doctor`, named by the first 16 hex characters
of the SHA-256 of the config path in the unit's `ExecStart`. On each
`GET /admin/doctor` the node reads only its own file, and only when the file
and every directory above it are owned by root and writable by root alone, the
file is a regular file of at most 64 KiB, and it holds a version 1 observation.
While the file is at most 45 minutes old (and dated no more than two minutes
ahead), it fills these 12 rows: `automatic_update.drop_ins`,
`automatic_update.generation`, `automatic_update.node_agreement`,
`automatic_update.observation`, `automatic_update.units`,
`binary.version_match`, `config.file_secret`, `data_dir.private`,
`process.orphan`, `systemd.crash_loop`, `systemd.private_tmp` and
`systemd.service_active`. `automatic_update.remediation` stays `root-only`: it
changes root-owned state and never runs from the timer. A stale or untrusted
file leaves the 12 rows `root-only`.

`doctor.root_observation` reports the file: `ok` with `age_seconds`; `warn`
with `reason` `root_observation_stale` (older than 45 minutes, or dated more
than two minutes ahead); `warn` with `reason` `root_observation_untrusted`
(owner, mode, link, size, version or content refused). With no file the row is
absent and the report is unchanged. The file holds only fixed row IDs,
statuses, fixed summaries and schema-typed fields, never a path, a secret, a
key or an address. The rows are for the operator: side-car scoped calls and
public routes never carry them. `ops.root_observation = false` makes the next
timer run remove the node's file. `sudo anvil doctor --report-json` computes
the same 12 rows directly instead of reading the file.

`anvil doctor --report-json` prints the same structured report model without
running repairs. The older `anvil doctor --json` warning-only output is
unchanged.

| ID | Applicability | Fields | Status rule |
|---|---|---|---|
| `api.auth_token` | configuration is loaded | `present:boolean` | warn when no operator token is configured |
| `api.cors` | the local API is running | — | warn when the status route does not answer CORS |
| `api.reachable` | configuration is loaded | — | fail when the local API is unavailable |
| `arc.policy` | ARC is enabled | `enabled:boolean` | warn when the enabled ARC policy is unavailable |
| `automatic_update.desired_state` | the data directory is readable | — | fail for unsafe or invalid desired state |
| `automatic_update.drop_ins` | a fresh authenticated root observation exists | — | root-only without a root observation |
| `automatic_update.generation` | a fresh authenticated root observation exists | — | root-only without a root observation |
| `automatic_update.node_agreement` | a fresh authenticated root observation exists | — | root-only without a root observation |
| `automatic_update.observation` | a fresh authenticated root observation exists | — | root-only without a root observation |
| `automatic_update.remediation` | a fresh authenticated root observation exists | — | root-only because it mutates root-owned state |
| `automatic_update.trusted_key` | the running binary can load its trust anchors | — | fail when the compiled trusted key is unavailable |
| `automatic_update.units` | a fresh authenticated root observation exists | — | root-only because systemd is outside daemon authority |
| `binary.version_match` | a fresh authenticated root observation exists | `unit:string` | root-only because the installed binary is root-owned |
| `brc121.journal` | BRC-121 is offered | — | fail for an unreadable, invalid, or full journal |
| `brc121.offered` | payments are configured | `enabled:boolean` | warn when the authenticated offer cannot be checked |
| `bsv.any_peer` | at least one BSV peer is configured | `count:integer` | fail when every configured peer is unresolved |
| `bsv.network` | [bsv] network is testnet | `network:string{testnet}`, `providers_off:string_array` | ok when every default provider and broadcaster has a testnet endpoint or an operator-set base; warn naming each one that is off (no confirmed testnet endpoint, no operator base); absent on mainnet |
| `bsv.peer` | a BSV peer is configured | `host:endpoint` | warn for an unresolved peer |
| `certgate.payments` | [certgate.payments] paths is set | `paths:integer`, `ready:boolean`, `spend_watcher:boolean`, `revocation_provider:boolean`, `verified:integer`, `refused:integer`, `revoked:integer`, `check_errors:integer` | always carries the fixed detail that the node is certificate-only for BRC-31: with `paths` set, every BRC-31 route on the node, gated or not, requires the certificate set at the handshake; fail when the gated paid routes have no certificate gate or no BRC-31 authentication, or revocation_check needs a spend watcher or revocation provider that is unavailable; ok otherwise, with the admission counters |
| `channels.earnings_refused` | channels are enabled | `count:integer` | warn when the earnings wallet has refused a closed channel's node output |
| `channels.near_lock` | channels are enabled | `count:integer` | warn when a close is unconfirmed with fewer than 6 blocks to its refund lock |
| `channels.overdue` | channels are enabled | `count:integer` | warn when a channel past its close height has no close broadcast |
| `channels.recheck` | channels are enabled | `count:integer`, `with_update:integer` | warn when a kept deposit proof awaits the header chain or an awaiting channel carries an accepted update |
| `channels.scheduler` | channels are enabled | `running:boolean` | warn when the close scheduler is not running |
| `channels.stale_tip` | channels are enabled | `stale:boolean`, `age_minutes:integer` | warn when the header tip is older than channels.stale_tip_minutes, so paid channel updates are refused |
| `channels.terminal` | channels are enabled | `count:integer` | closed channel records kept until channels.terminal_keep_blocks after their close confirmed |
| `channels.write_uncertain` | channels are enabled | `count:integer` | warn when a channel record is unavailable until restart |
| `config.declared_topic` | configuration is loaded | `item:string`, `code:string`, `topic:string`, `mode:string`, `ship_advertisable:boolean` | one result for each loaded or refused declaration |
| `config.deprecated_proof_scheme` | configuration is loaded | `count:integer` | warn when removed proof settings remain |
| `config.file_secret` | a fresh authenticated root observation exists | — | root-only because it reads the node config file; fail when that file sets a secret and another account can read it |
| `config.load` | always | — | fail when configuration cannot be loaded |
| `config.restart_scheduled` | node.settings_restart_hour is set and saved settings wait for a restart | `due_at:timestamp` | ok with the time of the next self-restart (RFC 3339, UTC); absent when the hour is unset or nothing waits |
| `config.warnings` | configuration is loaded | `count:integer` | warn when configuration has recorded warnings |
| `content.origin_cap` | content runtime state is available | `count:integer` | warn when configured origins exceed the cap |
| `content.isolated_host` | content.isolated_host is configured | `host:host`, `state:string{confirmed,redirect,access_controlled,identity_mismatch,unreachable}` | warn when wildcard DNS, TLS, routing, access control, or node identity prevents confirmation |
| `content.scan_incomplete` | content runtime state is available | `count:integer` | warn when a content scan is incomplete |
| `content.scoped_empty` | content serving mode is scoped | — | warn when scoped serving has no scope |
| `content.serving` | configuration is loaded | `mode:string{all,scoped,off}` | ok for the configured serving mode |
| `data_dir.envelopes` | configuration is loaded | `present:boolean` | fail when the directory is absent |
| `data_dir.headers` | configuration is loaded | `present:boolean` | fail when the directory is absent |
| `data_dir.invoices` | a wallet is configured | `present:boolean` | fail when the directory is absent |
| `data_dir.overlay` | configuration is loaded | `present:boolean` | fail when the directory is absent |
| `data_dir.owner` | the daemon account is available | `matches_daemon:boolean` | warn when ownership differs from the daemon user |
| `data_dir.private` | a fresh authenticated root observation exists | — | root-only because it reads the data directory modes; fail when the data directory or a child directory owned by the node user can be read by another account |
| `data_dir.proofs` | configuration is loaded | `present:boolean` | fail when the directory is absent |
| `data_dir.wallet` | a wallet is configured | `present:boolean` | fail when the directory is absent |
| `disk.space` | the path is configured | `path_kind:string{data_dir,tx_folder}`, `total_bytes:integer`, `available_bytes:integer`, `used_percent:number` | warn when space cannot be inspected |
| `dns.resolution` | a gateway DNS host is configured | `host:host`, `a:ip_array`, `aaaa:ip_array`, `cname:host`, `matches_api_host:boolean?`, `stale:boolean`, `omitted_count:integer` | warn on lookup failure or address mismatch |
| `doctor.root_observation` | a root observation file exists for this node | `reason:string{root_observation_stale,root_observation_untrusted}`, `age_seconds:integer` | ok with age_seconds while the file root wrote for this node is at most 45 minutes old; warn with reason root_observation_stale when it is older or dated more than two minutes ahead; warn with reason root_observation_untrusted when it is not a root-owned regular file that only root can change, of at most 64 KiB, holding a version 1 observation; absent when no file exists |
| `envelope.store` | the envelope store is configured | — | fail when the local envelope store does not answer |
| `federation.advert_url` | the SHIP/SLAP publication loop is configured to run | `public_url:endpoint`, `advertisable:boolean`, `paused_reason:log_template`, `failure_streak:integer`, `next_allowed:timestamp` | warn when node.public_url is not advertisable, the advert journal is unavailable, an eligible funding coin awaits confirmation, verified mint funding is unavailable or the mint failure streak is at least three |
| `gateway.acme_dir_mode` | gateway mode is enabled and the cache exists | `compliant:boolean` | fail when the cache mode is not 0700 |
| `gateway.acme_dir_owner` | gateway mode is enabled and the daemon account is available | `matches_daemon:boolean` | fail when the cache owner differs from the daemon user |
| `gateway.acme_replication` | gateway mode is enabled | `count:integer` | warn when no allowed peer can replicate challenges |
| `gateway.acme_tos` | gateway mode is enabled | `accepted:boolean` | warn until ACME terms are accepted |
| `gateway.allowed_peers` | gateway mode is enabled | `count:integer` | warn when a gateway mesh is open with no allowed peers |
| `gateway.api_ips` | gateway mode is enabled and an API IP is configured | `ip:host` | warn when the IP is absent from local interfaces or interfaces cannot be read, and fail when the IP is not public |
| `gateway.ip_cert` | gateway IP ACME is enabled | `ip:host`, `present:boolean`, `not_after:timestamp`, `last_renewal_error:string{authorization,configuration,connection,dns,rate_limited,storage,timeout,unknown}`, `acme_tos_accepted:boolean` | fail when terms are unaccepted or a certificate is missing or invalid; warn under 48 hours or after renewal fails |
| `gateway.certificate` | gateway mode and a host are configured | `host:host`, `present:boolean`, `not_after:timestamp`, `last_renewal_error:string{authorization,configuration,connection,dns,rate_limited,storage,timeout,unknown}` | warn when absent or renewal failed; fail when expired |
| `gateway.site_config` | site config is on | `host:host`, `code:string{too_large,invalid_json,duplicate_key,unknown_version,fallback_invalid,fallback_file_missing,fallback_duplicate,fallback_limit,header_unknown,header_duplicate,header_invalid,existing_not_enabled,inventory_reset,inventory_unwritten}`, `count:integer` | warn for observed site config or inventory issues |
| `gateway.content_scope` | gateway mode is enabled | `mode:string{site,any}` | warn for an unrestricted gateway scope |
| `gateway.scope_truncated` | gateway mode is enabled | `origin:string`, `limit:string{depth,outpoints,bytes}`, `value:integer` | warn when a cached site scope hit a walk limit |
| `gateway.default_header_fallback` | gateway mode is enabled | `present:boolean` | warn when a closed gateway retains the public fallback |
| `gateway.enabled` | configuration is loaded | `enabled:boolean` | ok for the configured state |
| `gateway.mode` | configuration is loaded | `mode:string{standard,gateway}` | ok for the configured node mode |
| `gateway.named_peers` | gateway mode is enabled | `count:integer` | warn when a gateway has no named overlay peers |
| `gateway.ordfs_txt` | gateway mode and a domain site are configured | `host:host` | warn when a site has no usable ORDFS TXT record |
| `gateway.port_443` | gateway mode is enabled | `configured:boolean`, `bound:boolean` | fail when configured but unbound |
| `gateway.port_80` | gateway mode is enabled | `configured:boolean`, `bound:boolean` | fail when configured but unbound |
| `gateway.public_url` | gateway mode is enabled | `present:boolean`, `published_by:string_array`, `not_chosen:string_array` | published_by names each path that publishes node.public_url beyond this node's own answers (ship_slap_adverts, uhrp_file_adverts, public_mesh_view, peer_exchange, push_subject); warn only on a node meant to be closed (named peers, unlisted or mesh.closed) where a path it did not choose (public_mesh_view, peer_exchange, push_subject) is on, naming those in not_chosen; ok otherwise |
| `gateway.sites_file` | gateway mode is enabled | `count:integer` | warn when the live site set is unavailable |
| `headers.checkpoint` | the header store is configured | — | fail when checkpoint integrity is damaged |
| `headers.height` | the header store is configured | `height:integer` | ok when the local header height is readable |
| `headers.prev_hash_mismatch` | the header store is configured | — | fail when linkage damage is detected |
| `headers.rules_damage` | the header store is configured | — | fail when stored headers violate enforced rules |
| `headers.rules_enforced` | configuration is loaded | `enabled:boolean` | warn when header rules are not enforced |
| `headers.sync_lag` | the header store is configured | `seconds:integer` | warn when headers are out of sync (stale last sync or tip mismatch) |
| `good_neighbour.outbound` | outbound monitoring is available | `duplicates:integer`, `limit_tripped:boolean`, `refusal_alert:boolean` | fail for a tripped limit, duplicate advert, or remote refusal alarm |
| `good_neighbour.repeated_logs` | outbound monitoring is available | `count:integer`, `template:log_template` | warn when log templates repeat |
| `identity.wif` | configuration is loaded | `present:boolean` | warn when identity material is not configured |
| `mempool.monitor` | a mempool monitor is configured | — | warn only when the configured monitor is disconnected |
| `mesh.live_peers` | the operator count or a published public count is available | `count:integer` | warn at zero when seeds are configured. The CLI public fallback leaves the count unavailable on closed or unlisted nodes |
| `mesh.peer_silence` | ops.watch_peers names at least one mesh peer | `watched:integer`, `silent:integer`, `silent_peers:string_array` | ok when no watched peer is silent; warn while one or more has had no live mesh connection and no frame for longer than ops.peer_silence_after; absent when ops.watch_peers names no peer other than this node; skipped as not_applicable when it does but the node runs no mesh |
| `mesh.seed` | a mesh seed is configured | `seed:endpoint` | warn when the API probe fails, using a host-matched named peer or header fallback if configured |
| `mesh.seed_scheme` | configuration is loaded | `count:integer` | warn for non-wss seeds on a standard node |
| `mesh.seeds` | configuration is loaded | `count:integer` | warn when no seeds are configured |
| `net.local_endpoints` | net.proxy_mode is all | `count:integer` | warn when a configured endpoint is a loopback or LAN address, which the proxy refuses |
| `net.onion_endpoints` | configuration is loaded | `unreachable:integer` | warn when a .onion endpoint is configured with no proxy to reach it; unreachable counts those endpoints |
| `net.proxy_answering` | a proxy mode uses a configured proxy | `answering:boolean` | warn when the proxy does not answer a SOCKS5 greeting |
| `net.proxy_mode` | configuration is loaded | `mode:string{off,onion,all}`, `proxy_set:boolean` | warn when onion has no proxy, or a proxy is set while the mode is off |
| `ohttp.key_unreadable` | OHTTP is enabled | — | fail when the key file cannot be read or decoded |
| `ops.alert_webhook` | ops.alert_webhook_url is set | `state:string{off,ok,failing}`, `last_error:string{status,timeout,dns,connect,tls,proxy_unreachable,onion_needs_proxy,refused,other}` | off (skipped) when the feature is not configured; warn (state failing) while any row's latest POST failed and is still owed, with its last error code; ok once every owed notification is delivered. The row is reported only while ops.alert_webhook_url is set |
| `overlay.declared_quota` | at least one declared topic is loaded | `topic:string`, `used_percent:integer` | warn for each topic at or over overlay.topic_quota_warn_percent, with a distinct refusal warning at overlay.topic_max_bytes; unavailable for a topic with no stored-size count |
| `overlay.declared_advert_retention` | a declaration is retained or retention storage is unavailable | `topic:string`, `refusal_code:string` | warn when advertisements are retained or withdrawal is paused |
| `overlay.declared_reindex` | at least one declared topic is loaded | `topic:string` | warn for each topic that needs reindexing |
| `overlay.lookup_index_incomplete` | overlay runtime state is available | — | warn when a built-in lookup index may be incomplete |
| `overlay.identity_evidence` | identity evidence status is available | `state:string{closed,complete,failed}`, `reason:string{manager_disabled}`, `paired:integer`, `promoted:integer`, `repaired:integer`, `refused:integer`, `pending_resolved:integer`, `orphans:integer`, `siblings_withheld:integer`, `unkeyed:integer`, `unresolved:integer`, `permanently_unresolved:integer`, `pending:integer`, `counts_readable:boolean`, `identity_rid_mismatch:integer`, `stray_rvo:integer`, `sweep_examined:integer`, `sweep_removed:integer`, `sweep_transient:integer`, `cleanup_ids_cleaned:integer`, `cleanup_siblings_withheld:integer`, `cleanup_transient:integer`, `cleanup_missing_revocation:integer` | report evidence reconciliation and outstanding rows to the operator. A disabled manager reports closed with manager_disabled |
| `overlay.identity_index` | identity index status is available | `state:string{closed,unconverted,converting,verifying,retrying,dirty,ready}`, `outcome:string{not_run,complete,incomplete}`, `rules:integer`, `converted:integer`, `indexed:integer`, `rewritten:integer`, `cleared:integer`, `clear_refused:integer`, `removed:integer`, `unreadable:integer`, `unpaired:integer`, `transient:integer`, `conflicts:integer`, `write_refused:integer`, `next_retry_seconds:integer`, `replayed_after_spend:integer`, `revelation_revoked:integer`, `not_identity:integer`, `refused:integer`, `gone:integer`, `revocations:integer`, `withheld:integer`, `counts_readable:boolean` | report identity index pass progress and aggregate counts to the operator |
| `overlay.index_completion_pending` | overlay runtime state is available | `count:integer` | warn while index completion is pending |
| `overlay.index_completion_abandoned` | overlay runtime state is available | `count:integer`, `legacy_without_beef:integer` | warn when index completion work was abandoned |
| `overlay.lookup_notify` | overlay runtime state is available | `count:integer` | warn for recent errors; fail when sustained |
| `overlay.member_peer` | named peers are configured | — | warn for a refused or unhealthy member peer |
| `overlay.member_sync` | named peers are configured | — | warn when named-peer synchronization is unhealthy |
| `overlay.stored_beef` | overlay storage is running | `count:integer` | warn while a read since the node started found a stored BEEF record it could not decode |
| `overlay.uhrp_legacy` | overlay is running | `legacy_submits:integer` | always ok; never warns or fails, so it never raises the alert webhook; legacy_submits counts current submits that admitted a legacy UHRP advert since the node started (not GASP or history), and the summary says so while it is above zero |
| `payment_paths.arc_enabled` | payments are configured | `enabled:boolean` | warn when priced paths are configured without ARC |
| `payment_paths.discovery` | at least one route quotes a positive price to a non-operator. Otherwise skipped as not configured | `present:boolean` | OK when every such route is covered by a positive or varying price entry or matching template. Warn when any is missing |
| `payments.brc105_recovery` | BRC-105 payments are taken | — | warn while a BRC-105 payment record left by a stop or an unfinished insertion is not yet inserted into earnings; each scan tick retries |
| `process.orphan` | a fresh authenticated root observation exists | — | root-only because process inspection and signaling are outside daemon authority |
| `spv.invalid` | the proof validator is configured | `count:integer` | warn when invalid proofs were observed |
| `spv.proofs_stored` | the proof store is configured | `count:integer` | ok when the proof count is readable |
| `status.warning` | local runtime warnings are observable | `item:string` | one warn row per current warning; one ok row when none |
| `storage.cap_exceeds_disk` | storage is enabled | `max_bytes:integer`, `limit_bytes:integer` | warn when storage.max_bytes is more than free disk plus stored bytes |
| `storage.blocklist` | storage is enabled | — | fail when the operator hash blocklist could not be read or decoded |
| `storage.draining` | storage is enabled | `files:integer`, `last_expiry:integer`, `reason:string`, `allow:string` | ok with the current drain state and write access mode |
| `storage.floor_reached` | storage is enabled | `free_bytes:integer`, `floor_bytes:integer` | warn when free disk less reserved bytes is at or under storage.min_free_bytes |
| `storage.public_url_missing` | storage is enabled | — | warn when node.public_url is not an HTTPS base URL |
| `storage.price_zero` | storage is enabled | `price_per_gb_month_sats:integer` | ok at any price; carries storage.price_per_gb_month_sats, and 0 is noted as the operator's subsidy, never a warning |
| `systemd.crash_loop` | a fresh authenticated root observation exists | `unit:string` | root-only because systemd is outside daemon authority |
| `systemd.private_tmp` | a fresh authenticated root observation exists | `unit:string` | root-only because unit inspection is outside daemon authority |
| `systemd.service_active` | a fresh authenticated root observation exists | `unit:string` | root-only because systemd is outside daemon authority |
| `version.latest_release` | the release observer is configured | `version:string`, `automatic:boolean`, `eligible_at:timestamp`, `advice:log_template{run: sudo anvil upgrade}` | warn on a failed release check or a newer release requiring manual action |
| `version.running` | configuration is loaded | `version:string` | ok for the compiled version |
| `wallet.nodepost` | only when the node advert journal has an alarm | `topic:string`, `txid:string`, `coin:string`, `blocks:integer`, `replacement_txid:string`, `tracker:host` | warn for a pending advert past the configured height threshold and fail for blocked journals or wallet read-back errors |
| `watch.site_version` | a watched site has an origin | `host:host`, `state:string{baseline,acked,new_version,expired,reset,unavailable}`, `unacked:integer`, `alert_epoch:integer`, `alert_key:string`, `pending:boolean` | warn on a new version or reset, and skip a settled site when the tracker is unavailable |
| `watch.site_config` | a watched site has an origin | `host:host`, `code:string{none,config_issue,config_dropped,header_dropped,not_observed,not_tracked,map_invalid}`, `seq:integer`, `alert_key:string`, `alert_epoch:integer` | report invalid maps and dropped headers, config issues, or an unavailable observation |
| `wallet.balance` | a wallet is configured | `satoshis:integer`, `unconfirmed_satoshis:integer`, `repair_outstanding:integer`, `repair_terminal:integer` | warn at zero balance when storage is enabled or holds unexpired files, or when the SHIP/SLAP publication loop is configured to run |
| `wallet.funding` | a wallet is configured | `count:integer`, `satoshis:integer` | warn when spendable default-basket outputs are not indexed as fundable |
| `wallet.outputs` | a wallet is configured | `count:integer` | ok when the output count is readable |
| `wallet.responding` | a wallet is configured | — | warn when wallet state is unavailable |
| `whatsonchain.chain_info` | the chain-info observer is configured | — | warn when the bounded chain-info probe fails |
| `x402.discovery` | at least one route quotes a positive price to a non-operator. Otherwise skipped as not configured | `enabled:boolean`, `present:boolean` | OK when every such route is covered by a positive or varying price entry or matching template. Fail when any is missing |

`gateway.certificate.last_renewal_error` is a stable code from this closed set
(stable from v3.9.0); any unrecognized error maps to `unknown`:

| Code | Meaning |
|---|---|
| `authorization` | The CA refused authorization or a challenge. |
| `configuration` | Local ACME configuration prevents renewal. |
| `connection` | The CA connection or TLS exchange failed. |
| `dns` | Required DNS data could not be resolved. |
| `rate_limited` | The CA applied an issuance rate limit. |
| `storage` | Certificate state could not be read or written. |
| `timeout` | Renewal exceeded its bounded deadline. |
| `unknown` | An error outside the stable set occurred. |

`federation.advert_url` uses `skipped` when federation publication is disabled.
For a mint funding warning, `paused_reason` is `advert_funding_unconfirmed`
when an eligible credited coin is waiting for its first block, or
`advert_no_verified_funding` when the node needs a mined funding coin.
In `/admin/doctor`, `wallet.balance.fields.unconfirmed_satoshis` adds the
credited, unmined portion of `fields.satoshis` when that value is available.

`ops.alert_webhook` (v3.10.2) is an operator-only row, absent for a scoped caller
and absent altogether on a node without `ops.alert_webhook_url` set. `state` is
`ok` or `failing` (status `warn`) in practice; `off` stays in the closed set but
the row is not reported while the URL is unset. A failing row carries
`last_error`, one of `status` (the answer was not 2xx), `timeout`, `dns`,
`connect`, `tls`, `proxy_unreachable`, `onion_needs_proxy`, `refused` or `other`.
A row never names a URL, host or raw error. The key, the webhook body and its
per-row rate limit are in [settings](operator/settings.md#v3102-alert-key-ops).

### SHIP and SLAP advertisements

`GET /admin/adverts` returns an array of records found locally for the node's
identity at any domain. Each row contains `protocol` (`SHIP` or `SLAP`),
`topic_or_service`, `domain`, `outpoint` (`TXID.VOUT`), and `state`.

| State | Meaning |
|---|---|
| `current` | Newest spendable record for its topic or service at the current `node.public_url`. |
| `stale_domain` | Spendable record for this identity at another domain. |
| `surplus` | Older spendable duplicate of a current record. |
| `unspendable` | The local store cannot supply the unspent output and its BEEF. |

`POST /admin/adverts/revoke` accepts one selection. Set `stale: true` to spend
`stale_domain` and `surplus` records, or provide an `outpoints` array of
`TXID.VOUT` strings. A current record requires its explicit outpoint. The
node skips unspendable records and funds the transaction fee from its wallet.
Listing and stale selection compare URLs with the same scheme, a
case-insensitive host, the default port omitted, and the root slash
omitted. An empty `node.public_url` makes a stale selection return 409.

A direct IPv4 or IPv6 loopback caller can supply an encrypted export as
base64 `identity_bundle` and its text `passphrase`. Either field is refused
with 403 when `api.trust_proxy` is enabled or when the request has any of
`X-Forwarded-For`, `X-Real-IP`, `Forwarded`, or `X-Forwarded-Host`. Ordinary
operator selections are available remotely. In bundle mode use `all: true` or `outpoints` to select
the retired identity's local records. The node uses the retired identity to
sign the selected advert inputs. Revocation spends the outputs as described
in [BRC-199 §1](https://bsv.brc.dev/overlays/0199#1-four-distinct-operations).
SHIP and SLAP token formats follow [BRC-88](https://bsv.brc.dev/overlays/0088#ship-and-slap-token-formats).

Set `dry_run: true` to receive `{selection, fee_satoshis}` without building or
spending a transaction. The fee estimate assumes one wallet funding input
and one change output. The only accepted `dry_run` values are the JSON
booleans `true` and `false`. A completed revoke returns
`{txid, revoked, fee_satoshis}` with the actual fee and included outpoints.

The withdrawal journal moves through `reserved` (wallet reference kept),
`submitted` (the shared poster has durably saved the signed transaction),
`admitted` (local overlay admission complete), `delivered` (every target
tracker acknowledged), and `done` (receipt saved), or ends at `lost` (a
competing spend settled its inputs). The shared poster owns chain
broadcasting and wallet proof merge. Startup resumes work on the saved
transaction and a disjoint selection can proceed while another is pending.

- **202** with `{"status":"pending","txid":"…"}` gives the durable txid while
  settlement, local admission, delivery, or the receipt checkpoint is
  outstanding. A withdrawal is admitted locally and sent to trackers only once
  it has settled (mined, with its proof merged), so the first answer is 202.
  It goes to the union, over its inputs, of the trackers that took each
  input's mint; an input with no such record (published before v3.10.2)
  adds the current tracker set. Every holder of any input sees the spend, and
  a tracker that never held an input admits nothing for it.
- **200** with `{txid, revoked, fee_satoshis}` confirms settlement, local
  admission and delivery.
- **503** with “pending, repeat the same request” also answers a selection
  that includes an output of a node mint that has not settled yet. Nothing is
  reserved; repeat once the mint has settled. A selection that spans more than
  one journaled mint, or a journaled mint and an already finished one, gets the
  same answer until every journaled mint has finished delivery (at most the
  seven-day tracker limit). To proceed at once, split the selection: one
  request per mint.
- **409** with `ERR_ADVERT_WITHDRAWAL_LOST` answers a repeat of a withdrawal
  that lost to a competing spend (for example of its fee input). It changed no
  store, the advert stays listed, and the node does not retry it; doctor reports
  `wallet.nodepost` reason `advert_withdrawal_lost` naming the output.
- **503** with `ERR_ADVERT_UNAVAILABLE` means a withdrawal request with no
  shared journal was refused before any wallet action.
- **503** with `ERR_ADVERT_UNAVAILABLE` and “pending, repeat the same request”
  means the node could not confirm durability or proceed with recovery.
  It supplies no txid. Repeat the same selection.
- **422** with `ERR_ADVERT_REVOKE_FAILED` requires certainty that the posting
  journal saved no signed withdrawal and that the wallet confirmed any
  required abort. While abort confirmation is pending, the node keeps the wallet
  reference and returns 503.
- **422** with `ERR_ADVERT_REVOKE_TOO_LARGE` means the signed withdrawal of a
  fresh request does not fit the journal's 8 MiB withdrawal limit. Nothing was
  saved or posted, the wallet confirmed the abort and the reservation is
  released. Repeating the same selection gets the same answer; select fewer
  outpoints, or use fewer or shorter tracker URLs. When recovery (a repeated
  request, startup, or a restored journal) meets the same refusal, the action
  may already have been posted, so the node never aborts it: it keeps the
  reservation, answers 503 pending, and doctor reports `wallet.nodepost`
  reason `advert_recovery_too_large`. Let other operator withdrawals finish,
  then repeat. A recovered withdrawal that does not fit the shared 16 MiB
  journal limit is kept the same way, with reason `advert_journal_full`.

A tracker delivery of an advert counts only when the tracker admitted it: its
submit reply must list the advert output for each topic sent, or, for an empty
entry (a tracker that already holds the transaction), one `ls_ship` or `ls_slap`
lookup on that tracker must list the outpoint. Otherwise the delivery is
retried as a failure is; when the seven-day window then drops a tracker that
never admitted it, doctor reports `wallet.nodepost` reason
`advert_tracker_not_admitted` with the tracker's host in `tracker`. The warning
is in memory only and clears on restart or on the next counted delivery to that
host. A withdrawal has nothing to admit and counts on a 2xx.

When withdrawals exist, `GET /admin/adverts` returns an object with `adverts`
and `withdrawals`. Each withdrawal reports its posting key, txid, journal state
and the shared poster's chain state. `pending` means the poster still tracks
the transaction. `wallet_readback_failed` means it reports a wallet alarm.
`untracked` means the poster has no current entry for that key.

An unreadable, corrupt, or oversized withdrawal journal returns HTTP 503
with `{"adverts":[…],"journal":"blocked"}` on GET and HTTP 503 with
`"journal":"blocked"` on new withdrawal requests. The node preserves the file
and refuses receipt lookup until it is valid. Restore a valid copy containing
the outstanding entries, then repeat the same selection. Startup can release
wallet actions that are provably unsigned. The journal holds up to 64 entries
and 8 MiB. New reservations can displace the oldest completed receipt at the
entry limit.

For a stuck withdrawal, check the shared posting alarm and wait for chain
settlement. The offline replacement procedure currently applies to adverts
with one held input. See [Pending node advertisements](operator/admin-api.md#pending-node-advertisements).

| Status | Code | Condition |
|---|---|---|
| 400 | `ERR_ADVERT_INVALID` | Invalid selection, request, or a bundle for the current node identity. |
| 403 | `ERR_ADVERT_BUNDLE_LOOPBACK_ONLY` | Either bundle field arrived outside a direct loopback request. |
| 404 | `ERR_ADVERT_NOT_FOUND` | A named outpoint is absent from the selected identity's local records. |
| 409 | `ERR_ADVERT_NOTHING_TO_REVOKE` | The selection has no spendable records, or stale selection has an empty public URL. |
| 409 | `ERR_ADVERT_WITHDRAWAL_LOST` | A repeat of a withdrawal that lost to a competing spend; nothing is retried and doctor names the output. |
| 422 | `ERR_ADVERT_BUNDLE_INVALID` | The bundle or passphrase failed validation. |
| 422 | `ERR_ADVERT_REVOKE_FAILED` | No signed withdrawal was saved to the posting journal and the wallet confirmed any required abort, or the dry-run fee estimate failed. |
| 422 | `ERR_ADVERT_REVOKE_TOO_LARGE` | A fresh request's signed withdrawal does not fit the 8 MiB withdrawal journal limit; it was aborted and its reservation released. |
| 503 | `ERR_ADVERT_UNAVAILABLE` | The wallet, overlay, or node advert journal is unavailable. |

## Traffic counters on `/stats` (v3.9.1+)

When the node is open and listed and `stats.public_traffic` is on (the
default), `GET /stats` carries a `traffic` object:

```json
{"totals": {"messages_delivered": 120}, "last_24h": {"messages_delivered": 9}, "as_of": "2026-12-06T10:00:00Z"}
```

`totals` and `last_24h` hold family totals up to the end of the last
completed hour. `as_of` is the start of the current hour, which never shows.
A closed or unlisted node leaves the block out. It carries no earnings and no
per-topic, per-identity or per-peer figure. Operators see every family,
including operator-only ones and earnings, in `GET /admin/node` under
`traffic`. The families are listed in [Counters](operator/counters.md).

`messages_delivered` does not count messages that came through a closed mesh
or a private peer class; the operator view counts those separately as
`messages_delivered_private`, so a node that opens later never publishes what a
closed mesh carried.


## Other

| Endpoint | Method | Auth | Description |
|----------|--------|------|-------------|
| `/explorer` | GET | No | Node explorer dashboard |
| `/app/{name}` | GET | No | Redirect to registered app |

`/app/{name}` and `/explorer` look at the newest 100 public `anvil:catalog`
envelopes. Set `api.app_publishers` to keep an app name tied to one publisher.

`/app/{name}` matches names case-insensitively and redirects to the newest
listing from the configured publisher or, for an unpinned name, the sole
publisher in that window. If an unpinned name has multiple publishers in the
window, the route returns HTTP 409 with code `ERR_APP_NAME_AMBIGUOUS`. Its JSON
`publishers` array has up to 16 entries, newest first, each with the compressed
signer key in hex as `publisher` and that signer's newest `content_origin`.

A publisher's newer private durable listing can replace its older public
durable listing. Both routes treat this as a withdrawal.

On `/app/{name}`, use `?publisher=<compressed-public-key-hex>` to select a
publisher and get a 302 redirect. A malformed key returns 400. A publisher
with no matching listing or one that differs from the configured pin returns 404.
`/explorer` ignores the publisher parameter.

`/explorer` follows the newest public listing from `api.explorer_publisher`
for the reserved explorer catalog name. If the publisher has no listing, the
pin is empty, or the catalog query fails, it redirects to `api.explorer_origin`
when set and returns 404 otherwise. Looking up the reserved name through
`/app/{name}` uses the same pin and requires a matching catalog listing.
A catalog miss on `/app/{name}` returns 404 with
`app not found in catalog or has no content_origin`. A catalog query failure
returns 500 with `catalog query failed`.

When the listing's content origin is a valid ORDFS site map with an
`index.html` entry, `/app/{name}` redirects to `/content/{locator}:-1/`, so it
opens the latest version and pages and assets keep their relative directory
links. A missing, invalid, or
unavailable map keeps the usual redirect to the content origin.
When content isolation is enabled, a map listing instead redirects to the
origin label host's `/`, and a single-inscription listing redirects to that
label host's `/content/{outpoint}`.

## Broadcast response shape (v2.1.0+)

`POST /broadcast` returns a structured response. Wallets should read the
derived `status` field for failover decisions; power consumers can read
the individual ARC state bits for telemetry.

```json
{
  "txid": "abc123...",
  "status": "propagated" | "queued" | "rejected" | "validated-only",
  "confidence": "spv_verified" | "partially_verified" | "unconfirmed" | "invalid",
  "stored": true,
  "mempool": true,
  "arc": { "submitted": true, "already_known": true, "tx_status": "SEEN_ON_NETWORK" },
  "message": "..."
}
```

Status derivation:

| Condition | status |
|---|---|
| `confidence == "invalid"` | `"rejected"` |
| `arc.submitted && tx_status == REJECTED` | `"rejected"` |
| `arc.submitted && tx_status ∈ {SEEN_ON_NETWORK, MINED}` | `"propagated"` |
| `arc.submitted && non-final ARC state` (RECEIVED, STORED, DOUBLE_SPEND_ATTEMPTED, etc.) | `"queued"` |
| No ARC attempt OR ARC HTTP failure (`submitted=false`) | `"validated-only"` |

The request body is a BEEF (raw bytes, or `{"beef":"<hex>"}` with a JSON
content-type) — the SPV contract carries the proof with the transaction.
Query `?arc=true` to forward to miners after BEEF validation; Anvil hands
ARC the transaction in extended format (BIP-239) so a 0-conf ancestor
doesn't draw a "460 Missing input scripts". ARC transport failures set
`arc.submitted = false` and surface the error in `arc.error`; consumers
should retry via another upstream (status will be `"validated-only"`, not
`"queued"`).

With `?arc=true`, a refused or ambiguous resubmission is checked against
independent transaction-status sources. A txid-bound network or mined answer
returns `arc.submitted=true`, the network's `tx_status`, and
`arc.already_known=true`. This resolution is not used by payment submission
paths. As of v3.8.0, `DOUBLE_SPEND_ATTEMPTED` without a mined confirmation is
non-final and derives to `"queued"`; consumers that treated it as `"rejected"`
must update that branch.

When inscription tracking is enabled, a verified spend of a currently tracked
tip can authorize its own broadcast without a bearer token or payment. The node
reserves the still-current tip, and checks the pending-link cap, before it
broadcasts. A failed broadcast releases the reservation; a successful one
records the link. `broadcast_tip_credential_used` counts only recorded links.

This free path accepts the token-forward output plus at most four other
outputs. Each non-token output locking script is limited to 200 bytes. The
token-forward output is not subject to that script limit because it carries the
new version's content. The normal paid and token paths retain their existing
transaction limits.

Tip-credential fall-through is not timing-padded. Response time can therefore
show whether an input names a tip tracked by this node. Tracked tips are also
announced publicly on the `ordtip:v1` gossip topic.

## BEEF response shape (v2.1.0+)

`GET /tx/{txid}/beef` returns a `source` field indicating where the
proof came from:

```json
{
  "txid": "abc123...",
  "beef": "hex-encoded-beef",
  "source": "cached" | "arc" | "woc",
  "confidence": "spv_verified"
}
```

Binary responses (on `Accept: application/octet-stream`) surface the same
value via the `X-BEEF-Source` header. Both JSON and binary responses include
`X-BEEF-Subject-Proven: true|false`; it reports whether the requested subject
transaction itself has a Merkle path, rather than only an ancestor having one.
Both headers are exposed to browser JavaScript by CORS. Wallets doing
multi-source BEEF chains should prefer `"cached"` from Anvil and fall back to a
direct upstream for `"arc"`/`"woc"` (passthrough).

On a cache miss, Anvil accepts a fetched BEEF only when its subject transaction
ID matches the requested txid and it passes local validation. When a cached
subject is still unproven, Anvil periodically attempts to refresh it. The cache
is upgraded only by a matching, subject-proven, locally SPV-verified BEEF. A
failed, mismatched, invalid, or slow refresh leaves the cached copy untouched
and serves that copy; if the refresh takes more than three seconds, it may
finish and populate the cache after the current response has returned.

## Verified spent status (v3.8.0+)

`GET /tx/{txid}/{vout}/spent` is a public, CORS-enabled check that returns
`spent`, `unspent`, or `unknown`. A spent answer includes the verified spending
transaction ID, its matching input index, and whether that spend was reported
confirmed. An unknown answer contains only one stable reason:
`rate_limited`, `timeout`, `source_not_found`, `not_enough_providers`, or
`providers_disagree`; upstream errors are never returned. A rate refusal
returns HTTP 429 with `Retry-After` and the JSON fields `status: "unknown"`
and `reason: "rate_limited"`.

A `spent` answer means Anvil fetched and hash-checked the spending transaction,
found the input naming this output, and verified that input's unlocking script
against the output under the output's script era. Anvil does not validate the
spender's other inputs, fees, ancestry, or finality, and `confirmed:false` is
not a finality guarantee. Apps that need full transaction validation should
validate the spender themselves under BRC-67/BRC-62.

An `unspent` answer means the output exists and two independent providers saw
no spend at `checked_at`. No one can prove an absence, so apps should recheck
before final settlement.

A spend that Anvil cannot verify counts as no answer. This includes a spender it
cannot fetch, an input that fails verification, and an output whose script era
it cannot establish, such as a source transaction whose status it does not
recognise. If other providers then report no spend, the answer can be
`unspent` even though one provider named a spender.

```json
{
  "txid": "abc123...",
  "vout": 0,
  "status": "spent|unspent|unknown",
  "spent_by": { "txid": "def456...", "vin": 1, "confirmed": true },
  "source": "mempool|mined",
  "providers_agreeing": 2,
  "reason": "not_enough_providers",
  "checked_at": "2026-11-29T12:00:00Z",
  "cached": false
}
```

Fields that do not apply are omitted. A malformed txid or vout returns 400. A
verified source transaction whose requested output does not exist returns 404
with `no such output`. The route has an eight-second deadline and a separate
per-IP limit; a limited request returns 429 with `Retry-After`.

## Mesh status response shape (v2.1.0+)

`GET /mesh/status` is the recommended wallet failover-decision endpoint
(CORS and rate-limited, no x402). Poll every 30–60 seconds.

```json
{
  "node": "anvil-prime",
  "version": "2.1.0",
  "headers": { "height": 944988, "work": "0x..." },
  "identity": "02...",
  "mesh": { "peers": 2, "peer_list": [...], "started_at": "...", "uptime_secs": 3600 },
  "peer_exchange": {
    "enabled": true,
    "advertised_url": "wss://anvil-prime.example/mesh",
    "advertise_state": "verified",
    "candidates": 12,
    "exchange_peers": 4
  },
  "activity": { "envelopes_received": 100, "envelopes_sent": 42 },
  "topics": [{ "topic": "oracle:rates", "count": 100, "age_secs": 30 }],
  "topics_total": 1,
  "topics_truncated": false,
  "overlay": { "ship_count": 7 },
  "upstream_status": {
    "broadcast": "healthy" | "degraded" | "down",
    "headers_sync_lag_secs": 12,
    "service_health": "healthy" | "degraded" | "broken"
  }
}
```

`topics` contains at most 1,000 public topics, ordered by `latest_at` newest
first and then topic name. `topics_total` is the number of public topics before
that cap, and `topics_truncated` reports whether the cap removed entries.

`peer_exchange.advertise_state` is `verified` for a derived address that passed
the self-handshake, `configured` for an explicit operator URL, `unverified`
while no derived candidate currently passes, `none` when no address can be
derived, or `off` when peer exchange is disabled. `candidates` is the bounded
signed-advertisement table size; `exchange_peers` counts only live connections
opened by peer exchange, not configured seeds or inbound connections.

`broadcast` reflects the ARC (or Arcade, post-migration) upstream health;
`service_health` is the *host-level* health of the anvil service itself
(v2.2.0+). Values:

- `healthy` — systemd reports active with a low restart counter
- `degraded` — activating, or a small number of restarts, or sibling unit has issues
- `broken` — crash-looping service OR an orphan anvil process is detected
  on the host (holds LOCK files, prevents clean starts)

Wallet consumers can distinguish a transient ARC outage from a local
service meltdown — both bad, different remediations. The node also
auto-heals the `broken/orphan` case on the next service restart via a
systemd `ExecStartPre=anvil doctor --locks-only` hook installed by
`anvil deploy` since v2.2.0 (renamed from `--fix-locks-only` in v2.3.0;
the legacy name is still accepted for backward compatibility).

Heartbeat envelopes published on the `mesh:heartbeat` topic carry the
same `upstream_status` so federation consumers can observe node health
without direct-polling every node. When peer exchange has a configured or
verified address, the payload also carries `"mesh_url": "wss://..."`. The
envelope signature authenticates that address to its publisher identity;
the field is omitted while advertising is off, unavailable, or unverified.
The payload may also carry `"api_url": "https://..."`, the node's
`node.public_url`, under the same signature. It is included only when the url
is https with a host, no userinfo, query or fragment, and at most 512 bytes
(a path is allowed); the node publishes topology (it is open and listed); and
the node's own self-check passed: `GET <url>/status` returned 200 with this
node's `identity_key`. The check runs at startup and every 30 minutes; a
failing check drops the field until a later check passes.
Private-home claims and acknowledgements are never included in this heartbeat
payload or in the peer-exchange status counters.

## Mesh nodes response shape

`GET /mesh/nodes` returns at most 500 nodes. `count` is the number returned,
`total` is the number before the cap, and `truncated` reports whether nodes
were omitted. Nodes remain ordered by source rank (self, direct peer,
heartbeat, overlay) and then name. Each node contains at most 100 topics. The
self node's topics are sorted by name; heartbeat topics keep their heartbeat
order. When a node's topics are capped, its optional `topics_total` gives the
number before that cap.

A request without a query omits `services`. Use `?include=services` to add
available service advertisements without filtering, or `?service=<name>`
to return only advertising nodes with that service and include their
advertisements. Names are 1–32 lowercase ASCII letters, digits or hyphens,
starting with a letter or digit. A malformed query, repeated option, invalid
value or raw query longer than 1,024 bytes returns 400
`ERR_MESH_SERVICE_QUERY`. Counts reflect the service filter when supplied.

On an open, listed node, `private_count` is the uncapped number of distinct
daily anonymous tags from its live unlisted peers and accepted listed-node
heartbeats, while `private_nodes` contains up to 500 `{tag, linked}` entries
sorted by tag. At most 128 valid tags are accepted from each heartbeat, and
each `linked` list contains at most 32 sorted listed identities.
An unlisted node is counted anonymously; a listed node, closed or open, is
counted by name and sends no tag. `linked` is the set of listed identities that
reported a connection to that tag. A stable peer set can let observers follow
the same hidden node across daily tag rotations, revealing its continued
existence and listed-node peer set, but never its identity, name, address,
version, height or topics. Closed or unlisted serving nodes omit both fields.

A node's `url` comes from its signed heartbeat `api_url` when it has a valid one
(same rule as above, plus a public host: an IP literal, a numeric last label
such as `127.1`, a single-label name such as `localhost`, or a name under
`.localhost`, `.local`, `.internal`, `.lan` or `.home.arpa` is ignored; the
scheme and host are served in lower case), and otherwise from the overlay SHIP
domain. `evidence.heartbeat_url` is `true` when the `url` came from a
heartbeat. A SHIP entry is an unsigned claim: a peer's claim naming one of the
node's own keys is ignored, and a `url` with `evidence.heartbeat_url` false is
only a claim by whoever sent it. The self entry's `url` is the configured `node.public_url`.

**Public topology (v3.9.0+).** One publication rule covers every public peer
name, list, description and count: the node must be open and listed, and the
identity must be unclassified or in a public class and not unlisted. A closed
or locally unlisted node publishes no peer list and reports zero. This applies
to `/mesh/nodes`, `/mesh/status`, `/status`, `/stats`, `/.well-known/anvil`,
`/overlay/lookup`, peer-exchange candidate and SHIP counts, slash warnings,
recent connections, and `mesh:heartbeat` reads through `/data`, `/topics`,
`/topics/mesh:heartbeat` and `/data/subscribe`. The node's own heartbeat is
self-advertisement and remains readable; another node's heartbeat must also
have arrived through a public path. The authenticated `/admin/node` and
`anvil info` operator views retain every peer and recent connection. Nodes
before v3.8.0 ignore the unlisted flag. See
[Unlisted nodes](MESH_PEERING.md#unlisted-nodes).

## Header status fields

The `headers` object in `/status` and `/stats` carries, beside `height`,
`work`, `hash`, `tip_time`, `sync_lag_secs` and `sync`:

- `difficulty_check` — `{mode, checked, mismatches, last_mismatch}`. Each
  header above the checkpoint is compared with the exact difficulty the
  network's algorithm requires. `mode` is always `observe`: a difference is
  counted and logged, the header is kept, and no warning is raised.
- `checkpoint` — `{height, hash, ok, state, stored_hash, error}`: whether the
  stored block at the checkpoint height (976000) is the checkpoint block.
  `state` is `match` (`ok: true`), `mismatch` (`ok: false`, with
  `stored_hash`), `unreadable` (`ok: null`, with `error`) or `not_reached`
  (`ok: null`, the tip is below the checkpoint height). A read error is never
  reported as a mismatch. A mismatch or an unreadable block adds a warning
  and is logged at ERROR once; sync keeps going, and `anvil doctor` offers a
  header rebuild.
- `rules` — `{mode, violations, last_violation, damage}`. `mode` is
  `enforce` (the default: a header that breaks the proof-of-work limit, the
  checkpoint or the difficulty floor is rejected) or `observe` (`[bsv]
  header_rules_enforce = false`: such a header is kept and counted once in
  `violations`, however many rules it broke, with the latest in
  `last_violation` `{height, hash, rule, error, at}`, whose `rule` lists
  every rule that header broke, comma-separated, in the order checked:
  `target_range`, `checkpoint`, `difficulty_floor`; any violation adds a
  warning). `damage`
  `{height, kind, error, at}` is the latest stored header below a new batch
  that the rules could not use: `missing`, `unreadable`, `undecodable`, or
  `unlinked` (not the block the header above it links to). The rules skip
  what they cannot use rather than stop sync, so damage adds a warning, is
  logged at ERROR once per height, and `anvil doctor` offers a header
  rebuild. Counts start at zero when the node starts.

The `error` in `checkpoint`, `last_violation` and `damage`, and the status
warnings that quote it, use a fixed vocabulary. Damaged-header and unreadable
checkpoint logs record the height, damage kind and fixed `error_class`.
A competing checkpoint log records the height and both block hashes.
Observe-mode validation logs name the height and failing rules. The
exact-difficulty observer logs the expected and actual bits and the height.
`last_violation.error` is `target out of range`, `checkpoint mismatch` or
`work below the difficulty floor`, or several of them joined by `; ` when the
header broke more than one rule. `checkpoint.error` and `damage.error` are
`no header stored at this height`, `stored header cannot be decoded` or
`storage read error (see the node log)`; `damage.error` can also be `stored
header is not the block the header above it links to` (kind `unlinked`).

`[bsv] header_rules_enforce` is absent from older configs, which keeps the
rules on. Setting it false logs a warning at startup, and `anvil doctor`
reports it in its Config section; it is meant only to unstick a node while
the cause of a rejection is found.

## Operator self-healing (v2.2.0+; ergonomics overhauled v2.3.0)

```
sudo anvil doctor                  # diagnose + prompt to fix each finding (default)
sudo anvil doctor --yes            # diagnose + fix without prompts (scripted)
sudo anvil doctor --no-fix         # diagnostic only (historical read-only mode)
sudo anvil doctor --locks-only     # kill orphan anvil processes, then exit 0
```

Since v2.3.0, `anvil doctor` is fix-interactive by default: every finding
shows a `[y/N]` prompt so operators get a guided walk-through without
having to remember a `--fix` flag. Legacy `--fix` and `--fix-locks-only`
flags from v2.2.x scripts are still accepted.

`anvil doctor` detects, remediates, and **verifies** the fix landed:

- **Orphan anvil processes** — a prior instance still holding LevelDB LOCK
  files, invisible to systemd. Caused the 12-day silent crash-loop before
  v2.2.0. Fix: SIGTERM then SIGKILL the orphan; verify no orphan remains.
- **Crash-looping systemd units** — `NRestarts > 5` AND `ActiveState ∈
  {activating, failed}`. Fix: `reset-failed` + `restart`; verify unit
  reaches `active/running` within 5s.
- **Stale header stores** — any `prev hash mismatch` error on the header
  sync path. Means the stored chain is reorg-incompatible with current
  BSV tip. Fix: wipe `<data_dir>/headers/*` (safe — only headers, preserves
  wallet/envelopes/overlay), restart services, verify lag drops within 45s.
- **Header store integrity** — `/status` reports a stored block at the
  checkpoint height that is not the checkpoint block (`headers.checkpoint`
  state `mismatch`), a checkpoint block that cannot be read (`unreadable`),
  or damage in the stored headers (`headers.rules.damage`). Sync keeps going
  in each case, so no lag or sync error shows it. Fix: the same header
  rebuild; verify `/status` no longer reports it and the rebuilt store's
  height has risen above 0 within 90s.
- **Version skew** — running process version ≠ binary on disk. Happens
  when a shared-binary upgrade restarts only some services. Fix:
  `systemctl restart` mismatched services; verify each reaches
  `active/running`.
- **Payment readiness** — each route that quotes a positive price to a non-operator must appear in live x402 discovery
  with a positive price or `price_varies`. A listed route template covers matching concrete paths.
  The discovery rows are skipped as not configured when no public route quotes a positive price.
  ARC must be enabled for BRC-121 and `X-Bsv-Payment`. The doctor reports the
  deprecated proof-only configuration separately and checks the BRC-121
  journal's size and oldest entry.
- **Gateway readiness** — mode and sites-file parsing, `_ordfs` TXT answers,
  listeners on ports 80 and 443, ACME terms, certificate cache state and
  permissions, closed-network peer settings, and replication connectivity.

`doctor --locks-only` is the safe subset wired into systemd's
`ExecStartPre` — runs on every service start so a node can recover from
orphan-lock contention without operator intervention.

## Operator upgrade ergonomics (v2.2.2+)

- **`anvil upgrade` auto-adds the ExecStartPre hook** to existing unit
  files. Operators who installed on a version prior to v2.2.0 pick up
  the self-heal mechanism the next time they upgrade — no manual
  systemd surgery required.
- **`anvil deploy` replaces the binary atomically** (`.new` staging
  file + `rename` over the live path). Safe to re-run while services
  are up; no `text file busy` errors even when legacy units with
  different names still hold the old binary.
- **`anvil upgrade` health-checks restarted units** at their configured
  `GET /status` endpoint and normally restores the previous binary after a
  failed check. Automatic rollback is suppressed once a migration starts. If
  the pre-start migration marker cannot be read, the units still start, but a
  later health failure also suppresses rollback because a startup migration
  cannot be ruled out.

## Operator custom capabilities (v2.1.0+)

Node operators can declare capabilities in the node config TOML. These
surface in `/.well-known/anvil` under `capabilities[]`:

```toml
[[capabilities.custom]]
type = "terms"
url = "https://example.invalid/terms"
```

Schema-less: any fields declared in the TOML pass through to the manifest.
`PATCH /admin/settings` replaces the complete `capabilities.custom` list, so
send every entry to retain. This setting takes effect after restart.

### GET /messages/subscribe (v2.1.0+)

SSE push for new BRC-33 messages. EventSource cannot perform BRC-31 or set
custom headers, so first mint an identity-scoped token with authenticated
`POST /messages/session`, then pass that scoped ticket via `?token=`. The
node-wide operator token is never accepted in a URL. Operator tooling must use
a streaming client that sends `X-Anvil-Auth` or `Authorization: Bearer`:

```js
const url = `http://localhost:9333/messages/subscribe?messageBox=avos.offer&token=${token}`;
const source = new EventSource(url);
source.onmessage = (e) => console.log(JSON.parse(e.data));
```

Each message arrives as a `data:` event with a monotonic `id:` field.
SSE pushes are asynchronous and best-effort; under overload, a push can be
dropped. `POST /listMessages` is authoritative. On reconnect, use
`Last-Event-ID` + `POST /listMessages` to backfill.

## v3.4 messaging configuration

The v3.4 API limiter keys default as follows; non-positive values fall back to
these defaults. With `trust_proxy = true`, `trust_proxy_hops` selects the
forwarded-for entry that many hops from the right.

```toml
[api]
trust_proxy_hops = 1
messagebox_rate_limit = 20
messagebox_rate_burst = 40
```

Message storage defaults apply on upgrade without a config edit. Byte quotas
count message body bytes. The pair and node limits cannot be disabled: a value
less than or equal to zero uses the default. Inbox limits use zero to disable
that dimension.

```toml
[messaging]
ttl_seconds = 604800
max_pair_messages = 1000
max_pair_bytes = 67108864
max_store_messages = 1000000
max_store_bytes = 2147483648
max_inbox_messages = 5000
max_inbox_bytes = 67108864
```

New gateway configs created with `anvil deploy --mode gateway` set
`[messaging] operator_reads_all_boxes = false`; existing configs keep their
configured value on upgrade.

## Authentication and payment

See [Authentication and payment](PAYMENTS.md) for bearer authentication, x402, BRC-121, direct payments, limits, and refusal handling.

BRC-121 refusals use the coded error body. The `description` and `error`
fields contain the same fixed text, prefixed with `BRC-121 payment refused: `.

| HTTP status | Code | Text after the prefix |
|---|---|---|
| 503 | `PAYMENT_KEPT` | the node retained the payment for recovery; do not pay again; retry the same request shortly |
| 503 | `PAYMENT_UNRECORDED` | the node could not reserve the payment; do not pay again; retry the same request shortly |
| 402 | `ERR_BRC121_REPLAYED` | payment was already used: one transaction pays for one request |
| 402 | `ERR_BRC121_NOT_ACCEPTED` | payment was not accepted |

The two 503 replies carry `Retry-After: 1`. Retry the same payment promptly.
If the node recorded the payment and could not mark it used in the journal,
it may treat the payment as used after about a minute and answer 402. One
payment buys one attempt, and a fee is never refunded. BRC-121 §§2 and 5
specify the offer headers and the 402 replay refusal.

**Direct payment scripts.** On a node with a wallet, each 402 that offers
`X-Bsv-Payment` gives the node's share a fresh P2PKH
`payee_locking_script_hex`, derived for the node alone and live for 10
minutes. The direct shape carries no challenge nonce, so a script is bound to
the request it was offered for (method, host, path and query), not to one
offer: a later request with the same method, host, path and query may pay any
live script offered for it. Each script admits exactly one payment. The node
claims it, durably, for the first transaction it checks, before that
transaction goes to the network, and refuses every other transaction to it
with the same 402 as a script it never offered for that request. After a 503
`ERR_PAYMENT_SUBMIT_UNCERTAIN`, retry the same transaction; for a new payment,
fetch a new offer. A coin that reaches a used script anyway, sent on chain
without the gate, pays for no request; the node's scanner keeps checking the
script until 24 hours after it expires and puts a coin it finds there in the
node's earnings.
With `payment.legacy_fixed_payee = true` (the default), a payment to the node's
fixed identity script is also accepted.

**BRC-105 multipart.** Every paid route with a request body accepts BRC-118
multipart payments: `POST /upload`, `POST /renew`, `POST /broadcast`,
`POST /data`, `/relay/q`, `POST /q/{id}` on a paid queue, and authenticated
(`auth = "brc31"`) side-cars, fixed-price or `pricing = "sidecar"`. Their
challenges advertise `X-BSV-Payment-Transports: header, multipart`, except a
challenge for a request whose `@bsv/sdk` 4.1.1 multipart retry would differ
from the quoted request (exactly `{}` under a JSON type on `POST /q/{id}` and
side-cars, or an empty typed body on side-cars), which stays header-only. The paid
`GET` reads are header-only. A signed payment form sent to a side-car with
`auth = "none"` is refused with `400 ERR_MALFORMED_PAYMENT` and never
forwarded. See
[large BRC-105 payments](PAYMENTS.md#large-brc-105-payments).

**BRC-105 payments** (see [PAYMENTS.md](PAYMENTS.md), "BRC-105 authenticated
payments"). The node verifies the Atomic BEEF against its own headers before
it records anything: a payment that does not verify is refused and may be
presented again once it verifies. A payment the wallet refuses conclusively is
forgotten, its prefix released. One whose insertion stays uncertain is kept
and retried by the node at each scan tick and at the next start; retrying the
same transaction is safe and adds no record.

BRC-31 authentication failures use the canonical `{status, code, description}` or
`{status, code, message}` JSON body. `CERTIFICATE_TIMEOUT` and `UNAUTHORIZED`
use `message`; the other stable BRC-31 authentication codes use `description`.

A signed general request, certificate request, or certificate response must
carry the same normalized identity key as the session named by `yourNonce`,
as the canonical client library requires, and an initial response may not
change the identity of a session that already has one. A session with no
identity accepts no general request, certificate request or certificate
response.

- A general request's identity is its `X-BSV-Auth-Identity-Key` header, read
  as the authentication middleware reads it. A mismatch is refused before
  certificate waiting and before the request body is read.
- A handshake message (`POST /.well-known/auth`) is checked after its bounded
  body is read and before the SDK processes it, so before its signature is
  verified. The node decodes the body with the middleware's own decoding call:
  the first JSON value, as the SDK's `AuthMessage`, where a repeated
  `identityKey` takes its last value and a `null` one changes nothing. The
  identity it compares is therefore always the identity the SDK verifies and
  stores. The body's `identityKey` is a handshake message's only identity:
  the `X-BSV-Auth-Identity-Key` header plays no part. A body that cannot be
  decoded that way is passed on unchanged, and the middleware refuses it with
  its own answer before any session is created or changed.

A mismatch receives HTTP `401`, `X-Content-Type-Options: nosniff`, and exactly
`{"status":"error","code":"ERR_AUTH_FAILED","description":"Authentication failed"}`
as `application/json`; `Accept: text/plain` receives `Authentication failed`
as `text/plain`, matching the authentication middleware. A client that follows
the protocol always sends the identity that opened its session, so it never
meets this refusal.

A client whose BRC-31 session was removed must start a new handshake. Reusing
the dropped session receives HTTP `401`, `Content-Type: application/json`,
`X-Content-Type-Options: nosniff`, and exactly
`{"status":"error","code":"UNAUTHORIZED","message":"Session not found"}`.
A go-sdk `AuthFetch` caller sees an authentication error with no response
object and does not automatically start a new handshake.

`api.brc31_max_sessions_per_source` caps the sessions one source holds. It
defaults to a tenth of `api.brc31_max_sessions` (`10000` at the default
`100000`), and may be set from `100` through `api.brc31_max_sessions`. A
session's source is the client of the initial handshake request that created
it, found as route admission finds it, including `api.trust_proxy` and
`api.trust_proxy_hops` (IPv6 clients by their /64). At its cap, a source's new
session removes that source's own oldest pending session, or otherwise its own
least recently used session, never another source's. An initial request from a
loopback, private or shared address with no trusted forwarded client cannot be
told apart from other local clients, so its session counts against one shared
unattributed source under the same cap. At `api.brc31_max_sessions` the node
removes the oldest unproven session of the source holding the most unproven
sessions, and only when no unproven session exists the least recently used
session of the largest source, so a client that fills its own source with
unproven sessions cannot push out proven sessions or those of a smaller
source.

`api.brc31_max_sessions_per_identity` caps the proven sessions one identity key
holds (default `1000`, or `api.brc31_max_sessions` when that is lower; range
`10` through `api.brc31_max_sessions`; a negative value is refused at load).
The identity in an initial handshake request is unsigned, so any client can
claim any identity, and a claim proves nothing. A session is proven once a
signed message from its identity has verified through it. Only proven sessions
count toward the cap; an unproven claim never counts and never removes a
proven session. A session proven over the cap removes that identity's oldest
proven session (by creation), never the session just proven and never another
identity's. An app server that holds more proven sessions on one key raises
this key.

Behind a proxy that is not on this host's loopback, set `api.trust_proxy`
(and `api.trust_proxy_hops` when there is more than one proxy). Without it the
node cannot tell the proxy's clients apart: when the proxy has a private or
shared address, such as a load balancer in a private network or a container
port proxy, every session is unattributed; when it has a public address, every
session counts against that address. Either way all of the proxy's clients
share one `api.brc31_max_sessions_per_source` cap (`10000` sessions by
default), and one client opening sessions can remove the others'.
A proxy on loopback is followed without `api.trust_proxy`, but only when it
sends `X-Forwarded-For`.

Routes that use the node's common CORS policy answer a preflight for the methods they serve with `204`, `Access-Control-Allow-Origin: *`, and the node's allow-list. This applies only when the path is already clean, has no ServeMux redirect, and the method named by `Access-Control-Request-Method` has a route. A browser app on another origin can therefore send the operator token, an app token, a payment header, or a binary body to them. A path-normalization or trailing-slash redirect keeps its redirect response, and a route that owns `OPTIONS` keeps its own response and CORS policy.

## Private envelopes

Only this node's operator token, sent as `X-Anvil-Auth` or
`Authorization: Bearer`, can read a `private` envelope. A payment—including BRC-121,
`X-Bsv-Payment`, or the deprecated proof path—and an `X-App-Token` never unlock
one. Credential-dependent reads are uncacheable: they use `Cache-Control:
private, no-store` and vary on both operator-token headers.

Without the operator token, exact `/data` reads use the public-only index and
peer catch-up uses the public prefix index. Private envelopes are also omitted
from `/topics`, topic details and identity lookups, `/stats`, `/mesh/status`,
and `/mesh/nodes`; a topic containing only private envelopes is omitted from
public topic lists. Private-only topics are not announced as heartbeat topics
and do not contribute heartbeat demand.

On SSE routes the operator token is read from a header only, never from a URL
query parameter. `/data/subscribe` consequently omits private envelopes unless
its streaming client sends the operator header; `/messages/subscribe` uses its
identity-scoped session ticket or an operator header as described above.

## Real-time Subscription (SSE)

Subscribe to new envelopes on a topic via Server-Sent Events:

```bash
curl -N "http://localhost:9333/data/subscribe?topic=oracle:rates:bsv"
```

Each new envelope is pushed as a `data:` event with a monotonic `id:` field.
A payload is redacted unless the client's payment or app token covers that
envelope by its own rules, the node's price included, the same as `GET /data`
(see [Authentication and payment](PAYMENTS.md)). The subscribe request's
payment, token and node price hold for the life of the stream. A `private`
envelope is never streamed to a client without the operator's bearer token —
a payment never unlocks one here either.

On reconnect, the browser's `EventSource` sends `Last-Event-ID` automatically.
Use `GET /data?since=TIMESTAMP` to backfill any missed events.

```js
const source = new EventSource('http://localhost:9333/data/subscribe?topic=my:topic')
source.onmessage = (e) => {
  const envelope = JSON.parse(e.data)
  console.log(envelope.topic, envelope.payload)
}
```

## Incremental Polling

Use `since` to only fetch envelopes newer than a given unix timestamp:

```bash
curl "http://localhost:9333/data?topic=oracle:rates:bsv&since=1711600000"
```

## Filtering by signer

`GET /data?topic=...&pubkey=KEY` keeps only envelopes signed by `KEY`, a
66-character compressed public key in hex (either case). Repeat the parameter
for several keys (at most 100): `&pubkey=KEY1&pubkey=KEY2`. A malformed value,
or more than 100, returns 400.

The filter runs before `limit` (and together with `since`), so `limit` counts
matching envelopes: `limit=1&pubkey=KEY` returns that key's newest envelope even
when other signers have newer ones. It applies the same way to a public read
and to an operator read. A public read looks through at most the newest 10,000
public envelopes of the topic when a filter is present; an operator read
filters the whole topic. The filter changes nothing about which envelopes a
caller may see: `private` envelopes still never appear in a public read.

## Future timestamps and a topic's rule-setter

`POST /data` refuses an envelope whose `timestamp` is later than the node's clock plus `envelopes.max_future_skew_secs` (default 600) with the usual `422` `{"error":"envelope rejected"}`. Gossip and catch-up drop such envelopes. A timestamp of `0` is accepted.

`POST /data` and gossip also refuse an envelope whose `topic` is longer than `envelopes.max_topic_bytes` (default 256, range 16 to 4096) with the same `422` `{"error":"envelope rejected"}`; gossip and catch-up drop it. A topic is the key of every index entry its envelope writes, and a public envelope writes one per `:` in it, so the bound keeps what one envelope writes small. Envelopes already stored are kept.

A topic's payment or token rule comes from its pinned rule-setter: the signer of the first public envelope on that exact topic that carried a rule (passthrough, split or token). Only that signer's later envelopes (timestamp not older than its last rule) change the rule; envelopes from other signers, backdated envelopes and `private` envelopes never do. An operator may set or replace the signer (`anvil topic-rule`, `topic_rule_signers`).

Pins are stored on the node. A pin formed by a durable envelope is permanent until an operator clears it, even after its envelopes are deleted. A pin formed only by ephemeral envelopes expires when its envelope does. Each later envelope from the pinned signer, received after the pin formed, moves the expiry to its own expiry if that is later. It does so whatever its signed timestamp (older and timestamp 0 included) and without changing the rule. A durable envelope from the signer makes the pin permanent. After a pin lapses the topic is unclaimed and the next rule-bearing envelope claims it. The rule itself changes only by the pinned signer with a non-zero timestamp not older than the recorded one, from either kind of envelope. `GET /topics/{topic}` reports the pinned signer and price.

Known limits:

- A pin lasts until its expiry. Only envelopes from the pinned signer, received after the pin formed, extend it. Other signers never do.
- Pins survive restarts, but expiry follows the wall clock and runs while the node is down. A forward clock step lapses pins early.
- Every stored pin counts toward `max_durable_store_mb`, not only durable or operator pins. The index and origin entries of durable envelopes stored by v3.10.2 or later count too; envelopes stored before the upgrade count by the envelope alone, as before, for as long as they are kept (a durable envelope is kept, so it does not convert), so an upgrade does not fill the store; a rollback to v3.10.1 and back keeps this accounting, and keeps those envelopes offered to public peers as they were. Expiring pins are still written when the durable store is full.
- At most 10,000 expiring pins are stored at once; a lapsed pin counts until the sweep deletes it. At the cap, a new ephemeral-only claim forms no pin, though its envelope is still stored. A later durable rule envelope from anyone can then claim the topic. Existing pins, durable pins and operator pins are unaffected. The node logs a warning and an operator health check warns while the store is at the cap. To hold a topic for sure, post one durable rule envelope or have the operator set the signer.
- The first claimer is per node, in that node's receive order, so two nodes can pin different signers. The operator override (`anvil topic-rule set`, `topic_rule_signers`) fixes it.
- After an operator clear, a NEW rule-bearing public envelope (or an operator set) pins the topic. An exact replay of a durable envelope the node already stores is a duplicate and does not pin. Config-declared entries are re-applied at boot.
- If the node cannot read or write a topic's pin (a store fault), it refuses the envelope with 503 `ERR_TOPIC_RULE_UNAVAILABLE` and `Retry-After`, and a content read on that topic answers the same 503 instead of the node's own price or a free redacted answer. Send it again once the store recovers. Any other storage fault while the node ingests an envelope (`POST /data`, or the operator's `POST /node/publish`) answers 503 `ERR_STORE_UNAVAILABLE` with `Retry-After: 1` and a fixed message; nothing was stored, so send it again. A refusal caused by the envelope itself (signature, size, dating, duplicate) stays 422. An envelope a peer sends while the node's store fails is not stored, delivered or forwarded and is not counted against the peer; catch-up stops at it and asks again on the next round.
- If a topic's stored pin cannot be decoded, paid reads of that topic (`GET` and `HEAD /data`, `GET /data/subscribe`) answer 503 `ERR_TOPIC_RULE_UNAVAILABLE` until an operator sets or clears the topic's pin (`anvil topic-rule set` or `clear`).
- `GET /topics/{topic}` names a pinned signer to anonymous callers only once that signer has a stored public envelope on the topic. Until then the answer is the one for an unpinned topic.
- On the first v3.9.2 boot, topics claimed under v3.9.1 only by ephemeral envelopes stay unclaimed until their app posts again. The operator can run `anvil topic-rule set` first.
- A publisher that always signs timestamp 0 stays fixed at its first rule. Its envelopes still keep the pin alive.
- Envelopes dated more than `envelopes.max_future_skew_secs` (default 600) ahead are refused.
- After a restart, catch-up runs newest-first, so on an unclaimed topic the first rule-bearing envelope ingested pins.

## Topic Metadata Convention

Apps can describe their topics by publishing a durable envelope to `meta:<topic>`:

```bash
curl -X POST http://localhost:9333/data \
  -H "Authorization: Bearer $TOKEN" \
  -d '{
    "type": "data",
    "topic": "meta:oracle:rates:bsv",
    "payload": "{\"description\":\"BSV/USD price feed\",\"update_interval\":\"60s\",\"schema\":{\"USD\":\"number\"}}",
    "durable": true,
    "ttl": 0,
    "timestamp": 1712345678,
    "signature": "...",
    "pubkey": "..."
  }'
```

The metadata is returned by `GET /topics/oracle:rates:bsv` in the `metadata` field.

## Publisher Identity Convention

Publishers can declare their identity by publishing to `identity:<pubkey>`:

```bash
curl -X POST http://localhost:9333/data \
  -H "Authorization: Bearer $TOKEN" \
  -d '{
    "type": "data",
    "topic": "identity:02abc...def",
    "payload": "{\"name\":\"BSV Rates Oracle\",\"description\":\"Real-time price feeds\"}",
    "durable": true,
    "ttl": 0,
    "timestamp": 1712345678,
    "signature": "...",
    "pubkey": "02abc...def"
  }'
```

Returned by `GET /identity/02abc...def` and included in `GET /topics/{topic}`.

## Operator Commands

```bash
anvil help                  # full command reference
sudo anvil info             # identity and funding address; operator token is redacted
sudo anvil info -show-secrets # include the full operator token
sudo anvil doctor           # validate config, connectivity, mesh health
sudo anvil token            # print the full operator token directly
sudo anvil box list         # capability boxes; box suspend|resume -box ID or -owner KEY
sudo anvil deploy --ownership-timeout 1h   # raise the 30m limit on one data directory ownership walk
sudo anvil push list        # web push devices; push remove -owner KEY -device ID or -orphans
curl -s localhost:9333/status   # node status
sudo journalctl -u anvil-a -f  # live logs
sudo systemctl restart anvil-a  # restart
```

Commands that call the running node send the operator token only to a listener
the node's own user runs (or root, or the user running the command, or a user
in `ANVIL_CLI_TRUSTED_LISTENER_UIDS`); otherwise they exit 1 without writing the
request. `anvil wallet` reaches the host `node.api_listen` names (loopback for
a wildcard), and `anvil wallet send` exits 1 with `outcome unknown: check anvil
wallet outputs before sending again` when the node's 200 answer has no `txid`
or `status`. `anvil deploy` leaves a multiply-linked file's owner alone and
names it on standard error. Details: [Local credential
safety](operator/admin-api.md#local-credential-safety-v3102).

## Release response headers

These response headers are part of the public API contract:

| Header | Meaning |
|---|---|
| `X-Origin`, `X-Outpoint`, `X-Ord-Seq` | Origin, served location, and sequence position for versioned content. |
| `X-Overlay-Cursor`, `X-Overlay-Truncated`, `X-Overlay-Omitted` | Overlay lookup pagination and bounded-result metadata. |
| `X-Overlay-Gasp-Enabled`, `X-Overlay-Gasp-Initial-Sync-Done`, `X-Overlay-Gasp-Interval-Secs`, `X-Overlay-Gasp-Last-Sync-Unix` | Overlay federation readiness and last-sync state. |
| `X-Overlay-Gasp-Topic-Sync-Done` | Since-boot GASP readiness for all topics bound to the answering lookup service. |
| `X-Overlay-Notice` | On a `200` answer from `POST /submit` or `POST /overlay/submit`: `uhrp_legacy_deprecated` when `tm_uhrp` admitted a legacy UHRP advert (v4 will refuse it), or `uhrp_legacy_refused` when this node has `overlay.uhrp_legacy_admit = false` and refused one. |
| `X-BEEF-Source`, `X-BEEF-Subject-Proven` | Source and proof state of a returned BEEF. |
| `X-Block-Height`, `X-Start-Height`, `X-Header-Count` | Height and range metadata on binary header responses. |
| `x-bsv-sats`, `x-bsv-server`, `X402-Receipt` | Payment offer and receipt metadata. |
| `X-Accel-Buffering` | Set to `no` on SSE responses so reverse proxies stream immediately. |
| `X-Content-Type-Options` | Set to `nosniff` on gateway site responses. |

## Error code index

In addition to the payment and messagebox codes described at their endpoints,
clients may receive the following stable codes:

- Request parsing and validation: `ERR_BAD_CONTENT_TYPE`, `ERR_BAD_REQUEST`,
  `ERR_EMPTY_BODY`, `ERR_INVALID_PARAMS`, `ERR_INVALID_SENDER`,
  `ERR_INVALID_TRANSACTION`, `ERR_MALFORMED_SCRIPT`, `ERR_MISSING_TXID`,
  `ERR_READ_BODY`, `ERR_VALIDATION_BUDGET`, `ERR_BEEF_TOO_COMPLEX`.
- Topic and submission handling: `ERR_BAD_TOPICS`, `ERR_EMPTY_TOPICS`,
  `ERR_MISSING_TOPICS`, `ERR_UNKNOWN_TOPIC`, `ERR_SUBMIT_FAILED`,
  `ERR_ARC_INGEST_FAILED`.
- Authentication and certificates: `ERR_AUTH_FAILED`, `ERR_BRC31_REQUIRED`,
  `ERR_BRC31_UNAVAILABLE` (503, a node with no wallet),
  `ERR_CERTIFICATE_REQUIRED`, `ERR_RESPONSE_SIGNING_FAILED`,
  `CERTIFICATE_TIMEOUT` (408), `ERR_AUTH_CAPACITY` (503).
- Gateway registration: `ERR_INVALID_DOMAIN`, `ERR_DOMAIN_LIMIT`,
  `ERR_DOMAIN_REGISTERED`, `ERR_NOT_REGISTRATION_OWNER`,
  `ERR_REGISTRATION_NOT_FOUND`, `ERR_REGISTRATION_WRITE`, `ERR_SITE_LIMIT`.
- Payment state: `ERR_PAYMENT_HEADERS_BEHIND`.
- The side-car control listener returns `ERR_SIDECAR_RATE` (429) when the
  side-car exhausts its 100-request burst. The allowance refills at 50 requests
  per second.
