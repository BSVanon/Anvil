# Building on Anvil

Anvil is transport for BSV applications. A node moves, stores, verifies, and
serves what an application sends. Meaning, business rules, user interfaces,
encryption, and user policy stay in the application.

For every route shape and response field, see [API Reference](API_REFERENCE.md).
Operators set the documented configuration; applications use the public routes.

## Chain access — want chain facts or broadcast → use chain routes

| Want | Use |
|---|---|
| Broadcast, safely retrying the same transaction | `POST /broadcast?arc=true`; repeat submission is idempotent. |
| A BEEF proof and its transaction | `GET /tx/{txid}/beef`. |
| Headers for proof verification | `/chaintracks/v2` or `/headers/range`. |
| Confirmation state | `GET /tx/{txid}/status`. |
| Verified spent state | `GET /tx/{txid}/{vout}/spent`; control cache and rate with `spent.unspent_ttl` and `spent.rate_per_min`. |

## Overlay hosting — want a node to host app state → use a topic

Submit and query through `POST /submit`, `POST /lookup`,
`GET /listTopicManagers`, and the compatibility `/overlay/query` route.
SHIP and SLAP discovery and GASP synchronization are node work.

A new topic is a declaration in the node data directory, not compiled code. See
[Declaring a topic](DECLARING_A_TOPIC.md). Operators manage it with
`sudo anvil topic list|check|add|remove|reindex|prune` or
`GET /admin/topics`; `PUT|DELETE /admin/topics/{manager}`. `overlay.builtin_topics` selects the five
built-in topics; `overlay.topic_max_bytes` separately caps the declared index and stored-output bytes. The stored-bytes side counts each transaction's BEEF once per topic plus an allowance for every stored output's record and index entries, 780 bytes plus 6 per byte of the topic name (so a transaction with many small outputs counts what it writes; outputs stored before v3.10.2 count by their BEEF alone, as before); at or over either cap the topic refuses new admissions.

## Messaging — want identity-to-identity messages → use messagebox

Use `/sendMessage`, `/listMessages`, `/acknowledgeMessage`, and
`/messages/subscribe`, authenticated with BRC-31. Encrypt message content in
the application. Operators configure message retention and relay policy under
`[messaging]`; the node does not interpret a message's meaning.

## Data gossip — want signed off-chain records → use envelopes

Use `POST /data`, `GET /data?topic=`, and
`GET /data/subscribe?topic=`. Set an envelope's `private` flag to keep it
off public HTTP reads; encrypt application data when the node operator must not
read it. The node gossips signed envelopes by topic and TTL. It does not decide
what an envelope means.

## Content serving — want output bytes or tracked content → use content routes

Use `GET /content/{txid}_{vout}` or `GET /content/{origin}?seq=N`.
Operators choose `content.serve = "all"|"scoped"|"off"` (default
`all`) and may configure `content.tx_folder`. A gateway's site content has
its own configured scope.

When a node enables `content.isolated_host`, a top-level navigation to
`/content/...` redirects to that application's own subdomain. Versions keep
the first outpoint's subdomain only when the node tracks that origin, so browser
storage and browser-wallet grants remain with a tracked application across
updates. An untracked outpoint, or one whose origin resolver is unavailable,
gets its own requested-outpoint label instead. Root-relative content and API
calls continue to work because every existing node route is available on the
subdomain.

These label hosts are separate browser origins. If `content.isolated_host` is
under the node's own registrable domain, however, they are still the same site:
SameSite cookies ride along, process (Spectre) isolation is weaker, and a
`Domain=` cookie set by one app is readable by every app below that parent. Use
a separate registrable domain for content, as `githubusercontent.com` is
separate from `github.com`. Apps should keep state in localStorage or IndexedDB,
never cookies. The node API neither reads nor sets cookies.

BRC-100 wallet prompts identify an app by this origin label, not a friendly app
name. Users and app authors should compare it with the app's published origin
outpoint. To compute it, base32-encode the 32 display-order txid bytes with the
lowercase RFC 4648 alphabet and no padding (a 52-character txid part), then add
`-` and the decimal vout.

Without content isolation, pages below a node's `/content/` path share the
node's browser origin, including storage and browser-wallet permissions. Apps
that need a distinct origin should use a node with content isolation or a site
host with its own hostname. Fetches, subresources, `?raw` reads, HEAD, and
requests without top-level navigation fetch-metadata headers never redirect.

## Payment for node services — want to charge for a node route → use x402 or BRC-121

Read `GET /.well-known/x402` and use the documented x402/BRC-121 payment
flow. `api.endpoint_prices`, `api.payment_satoshis`, and related operator
settings price the node's own services only. Build payment for application
goods with chain access instead.

## Auth — want authenticated node access → use BRC-31 and app tokens

Use `GET /.well-known/auth` and BRC-31 mutual authentication. Operators set
`api.operator_keys` for administration. Applications use app tokens for
their own topic access. A node identity key and operator token never appear in
a public response.

## Mesh — want nodes to exchange transport data → use mesh configuration

Operators configure `mesh.seeds`, `mesh.allowed_peers`,
`overlay.named_peers`, `mesh.unlisted`, and `[[mesh.classes]]`. Peer
classes use `receive_topics`, `send_topics`, `send_deny_topics`, and
`exposure`; configure these with `anvil config set` or
`PATCH /admin/settings`, then restart. See [Mesh Peering](MESH_PEERING.md)
and [Peer classes](operator/mesh-classes.md).

Gateway peers may use `wss://<api_host>/mesh`; after both peers run v3.9.0,
an operator may set `node.listen = ""` and restart to turn off plaintext
mesh listening.

## Operations — want to operate a node → use operator tools

Install and update with `anvil deploy` and `sudo anvil upgrade`.
`anvil doctor`, `GET /status`, `GET /admin/node`, and
`GET /admin/doctor` report health. Use `sudo anvil config show|get|set|unset`
or `GET|PATCH /admin/settings` for settings. Auto-update policy is
`anvil upgrade auto on|off|status` or `GET|PATCH /admin/upgrade`.
`upgrade.discovery` selects `hosted_then_chain` (default), `hosted`, or
`chain`; chain results still need the compiled release-key signature.

## Newer primitives (v3.9.1)

Each entry names what the node gives you and what stays yours. Limits
and defaults are in [Settings](operator/settings.md). An operator can turn
each of these off, so a route that answers 404 with a `..._DISABLED` code is
off on that node.

### Queues and feeds — want one-way delivery to an identity → use a queue; want one writer, many readers → use a feed

- **Build on:** `POST /queues/create`, then `POST /q/{id}` for senders (see
  [Capability queues](API_REFERENCE.md#capability-queues-v391)). A sender needs
  no login and the node stores no sender identity. For one owner and many
  readers use `POST /feeds/create`, `/feeds/post`, `/feeds/issue`, and
  `GET /f/{id}?since=` (or the same path as an event stream).
- **The node does:** checks size and encoding, stores the body as sent,
  applies the owner's quotas, expires old items.
- **Your app does:** encrypt every body; decide who gets a queue secret or a
  read secret and when to rotate or revoke it; group fan-out (the node has
  none); what a post means.

### The claim pool and toll — want to hand out one-time items → use a pool; want paid inbound mail → use a toll

- **Build on:** `POST /pools/publish` for the owner and `POST /pool/{id}/claim`
  for anyone. A paid queue can name a pool as its `toll_pool_id`; each quote
  takes one BRC-29 key ID from it (see [Claim pools](operator/claim-pools.md)).
- **The node does:** hands out each single-use item once, never twice, even
  after a crash; derives the toll script and shows the owner a receipt.
- **Your app does:** choose and keep the key IDs, internalize the toll
  output in its own wallet, decide what an item is (an address, a voucher, a
  code) and what the fallback item means. The node never reads an item.

### The owner relay — want to post to someone else's queue without showing your address → use the relay

- **Build on:** `POST /relay/q` over BRC-31, from any identity the node
  admits. The destination sees the node's address.
- **The node does:** forwards the body and the payment and capability
  headers to a public HTTPS queue path, caps size and time, and returns the
  destination's answer inside a 200 envelope. It never pays for you.
- **Your app does:** build the payment for the destination, and read the
  status inside the envelope. A relay hides your address from the
  destination, not from the node you relay through.

### Backup homes — want a recipient reachable when one node is down → use a home set

- **Build on:** the owner signs a home record naming one to three nodes and
  sends it with `POST /messages/home`. Anyone sending to that identity tries
  one named home and moves to the next on failure.
- **The node does:** copies messages, queue sends and feed posts to the other
  named homes, clears an acknowledged copy everywhere, and catches a returning
  home up. Records go only to the named homes.
- **Your app does:** choose the homes, renew the record, and read from
  whichever home is up. Cross-node messages are origin-attested gossip, not
  an end-to-end signature; sign inside the body if you need that.

### Payment channels — want many small payments to one node → use a channel (when the operator enables them)

- **Build on:** the `bsv-channel/v1` routes and the `x-bsv-channel-*` headers
  (see [Payment channels](API_REFERENCE.md#payment-channel-core-v391)).
  `channels.enabled` is off by default, so check the node's
  `/.well-known/x402` for the method first.
- **The node does:** checks each update, settles the channel before its refund
  lock, and credits its share to its own earnings.
- **Your app does:** keep the payer's key and the latest signed update, watch
  the lock time, and pay another way when the node refuses an update.

### BRC-105 payment — want to pay a node's price from an authenticated session → use BRC-105

- **Build on:** a BRC-31 client that answers the 402 challenge. The response
  carries a derivation prefix; pay with an Atomic BEEF and send it as a JSON
  object in `X-Bsv-Payment`. See [Payments](PAYMENTS.md).
- **The node does:** checks the price of the route actually served, checks the
  proofs against its own headers, and uses each prefix and transaction once.
- **Your app does:** build the transaction with its own wallet. A node fee is
  for one attempt and is never refunded. Payment for your own goods is not the
  node's service; use chain access for that.

### Storage — want a file kept for a time → use the storage host

- **Build on:** `POST /quote` for the price, `POST /upload` with a BRC-31
  identity and BRC-105 payment, then `PUT /put`. Read with `GET /cdn/{objectID}`.
  Extend with `POST /renew`. The node advertises each file on `tm_uhrp`.
- **The node does:** hashes and checks the upload, serves it by a random
  object ID, deletes it when retention ends, and lets its operator delete or
  block content.
- **Your app does:** encrypt anything private, track the UHRP URL and the
  expiry, renew before it lapses, and pool several operators if it wants
  copies. The node does not replicate between operators.

### OHTTP — want the node not to learn the client's address → use the gateway with a relay

- **Build on:** `GET /.well-known/ohttp-gateway` for the key configuration,
  then send RFC 9458 encapsulated requests through a relay you or a third
  party runs. The inner request may target only that node.
- **The node does:** decrypts, runs the request through its normal routes with
  no client address, and encrypts the answer.
- **Your app does:** run or choose the relay, refetch the key on a key-ID
  refusal, and avoid putting an address in the request body. OHTTP hides the
  client's address, not the request's contents from the node. Streaming
  requests are refused.

## Deciding where work belongs

A node transports application data; an application gives that data meaning.
When asking for a change, expect one of four practical answers:

- It is already possible: use the named route or setting.
- Build it in the application: combine the existing transport primitives.
- It is a missing generic primitive: it may belong in the node as a route,
  setting, or mechanism that every application could use.
- It is out of scope: it is unsafe, conflicts with the standards, or asks the
  node to carry one application's policy or business rules.

A request tied to a particular application's data model, privacy policy, or
interface normally belongs in that application.
