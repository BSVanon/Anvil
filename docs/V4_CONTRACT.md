# The Anvil contract (v3.9.1, the set that freezes as v4)

Anvil is transport for BSV applications. A node moves, stores, verifies and
serves what applications send it. Applications do everything else. This page
is the contract between a node and the people who build on it. It says what
the node promises, what it does not, and where it departs from a published
standard.

For route shapes see the [API reference](API_REFERENCE.md). For where each
primitive fits an application see [Building on Anvil](BUILDING_ON_ANVIL.md).
For operator settings see [Settings](operator/settings.md).

## What freezes

The set is nine primitive families. v3.9.1 is the release that closes the
gaps in them. After the v4 freeze a release carries only:

- bug fixes and security;
- alignment with the BRCs;
- scale and operations work;
- a new primitive that is generic, that applications cannot build from the
  existing ones, and that closes a whole category rather than one request.

A node is not asked to learn an application's meaning, rules, privacy policy
or interface. A request of that kind belongs in the application.

## The nine families and what v3.9.1 closed

| Family | Already in place | Closed in v3.9.1 |
|---|---|---|
| 1. Chain access | Broadcast across a broadcaster walk, raw and BEEF transactions, merkle proofs, headers and chaintracks, transaction status, verified spent status. | The chaintracks v1 source answers `getChain`, `getInfo`, `findChainTipHeaderHex`, `findChainTipHashHex` and `getHeaders`. Every address the node parses is checked for its base58 checksum. |
| 2. Overlay hosting | SHIP and SLAP, topic admission and lookup, GASP sync, declared topics. | `overlay.publish_topics` publishes SHIP and SLAP adverts for exactly the hosted names an operator lists, on any node. A declared topic has a byte quota. A transaction that spends a topic's outputs and admits nothing is passed on, as the reference engine does. Outbound overlay work has per-host and daily limits. |
| 3. Messaging | Message box (BRC-33 shape), live streams. | The canonical `recipients[]` send and `GET /permissions/quote`. Capability queues, paid queues with a toll, feeds, claim pools, web push, the owner relay, backup homes on any mesh, acknowledgement that clears every home, and an oblivious HTTP gateway. |
| 4. Data gossip | Signed envelopes by topic and TTL, the `private` read gate. | `GET /data` filters by signer with `pubkey`, up to 100 keys. The envelope index pass skips and counts unreadable records. |
| 5. Content serving | `/content` with `all`, `scoped` or `off`, and `tx_folder`. | The `/content` modes are unchanged. The storage host is new: quote, upload, put, find, list, renew and `/cdn`, with operator delete, a hash blocklist and pull by hash. Storage can drain new files and renewals while continuing paid reads. |
| 6. Payment for node services | x402 label with BRC-121, direct `X-Bsv-Payment`. | BRC-105 on every paid route. Payment channels (off by default). Storage pricing. A paid fallback for the owner relay. Earnings kept in separate pots, and `anvil wallet withdraw`. |
| 7. Auth | BRC-31 and BRC-103 mutual auth, operator keys, app tokens. | Session caps per source and per identity. A cap on the body read from a peer's handshake answer. Capability boxes, which take sends with no identity. Operator suspension of boxes, owners, pools and feeds. |
| 8. Mesh | Peering, open and closed mode, allowed peers, peer classes, the unlisted flag. | Backup homes work on an open mesh. Records and copies go only to the named homes. Tests prove that data from a closed network or a private peer class stays off public peers. |
| 9. Operations | Install, signed upgrades, doctor, admin API with CLI parity. | Persistent traffic counters, `log.client_addresses`, the outbound proxy (`[net]`), a service registry in `anvil info`, `config show --changed`, a heartbeat monitor, and `anvil` commands for storage, wallet, boxes, channels, OHTTP and BRC-105 recovery records. |

## The payment label

"x402" is the name Anvil gives its own HTTP 402 payment flow. It is a label,
not a claim of conformance. It is not BRC-120. It is not the x402 foundation's
version 2. A client that expects either will not find those wire formats. The
payment methods a 402 response offers are listed in
`GET /.well-known/x402` and described in [Payments](PAYMENTS.md): BRC-121,
BRC-105, direct `X-Bsv-Payment`, and, when the operator turns it on,
`bsv-channel/v1`.

A node charges only for its own services. It does not collect payment for an
application's goods.

### The `X-Bsv-Payment` format rule

The header has two shapes, and the node tells them apart by the first
character:

- A value that, after optional white space, is one JSON object is a BRC-105
  payment. It is never retried as a raw transaction. If it is too large or
  malformed it is refused as BRC-105.
- Any other value is a direct payment: an Extended Format (BRC-30)
  transaction, as hex or base64.

Atomic BEEF in the direct shape is not parsed. Send it inside a BRC-105 JSON
object.

### The fixed-address payee is deprecated

The older direct payment paid a fixed script derived from the node's identity
key. The node now offers a fresh script for each request. The fixed payee is
deprecated. `payment.legacy_fixed_payee` stays `true` by default so that
clients that kept the older payee keep working. Move your clients to the
script in the offer, then set the key to `false`. With it off, a payment to
the fixed script gets a 402.

## Cross-node messages are origin-attested gossip

A message that crosses from one node to another travels over the mesh as
gossip. The node that first accepted it attests who sent it after
authenticating the submission. The listing shows this as `senderAttestedBy`:
`local`, or the origin node's public key. That is not an end-to-end sender
signature. An application that needs one signs inside the message body.

Backup homes follow the model of BRC-34 (PHIP) in one respect only: the
recipient authorizes each home with its own signature. There is no on-chain
PHIP token and no `/propagateMessage` route. The authorization is an
owner-signed home record, carried over the mesh to the named homes and to no
other node. BRC-34 itself says it has no known implementations. Do not expect
a PHIP client to interoperate.

## Named divergences

These parts of Anvil have no published standard, or depart from the nearest
reference. Each is deliberate. A change to one is a change to this contract.

| Part | The reference | How Anvil differs |
|---|---|---|
| Capability queues | None. Message box (BRC-33) names its recipients. | A queue takes sends with no sender identity and stores none. Routes are `/q/{id}` and `/queues/*`. A queue may carry a toll. |
| Feeds | None. | One owner posts ciphertext. Members read with a per-member secret and no login. Posts are never gossiped. Every refusal reads alike. |
| Claim pool | None. | Anyone claims one opaque item with no login. A single-use item needs the capability of a live queue of the same owner. |
| Owner relay | None. | An admitted identity sends a signed envelope to a public queue on another host. The destination sees the node's address, not the client's. The node never pays. |
| Operator suspend | None. | An operator can suspend a box, an owner, a pool or a feed. Stored data stays. Suspension is local to each node. |
| Payment channels | A draft, `bsv-channel/v1`, not a BRC. | Off by default. The differences from the draft are listed in the [API reference](API_REFERENCE.md#divergences-from-the-draft-for-the-drafts-reference). |
| Operator delete | The storage reference has no operator takedown. | An operator can delete a stored file, block a content hash, and pull a file by hash from a public HTTPS source. A takedown revokes the file's adverts first. |
| Publish-chosen-topics | The reference advertiser publishes the topics it hosts. | `overlay.publish_topics` lets an operator choose the exact hosted names to advertise. It revokes only the node's own adverts outside the list. |

Smaller divergences, such as answer shapes for `deviceId` and `createdAt` in
push, and how the message box treats duplicate IDs, are listed where the route
is documented.

## What the node does not do

- It does not read application data. It carries ciphertext.
- It does not decide who may be a member of an application, or what a member
  may reveal.
- It does not log who its clients are (see [Logging policy](LOGGING_POLICY.md)).
- It does not refund a node fee. A payment buys one attempt.
- It does not add a compiled-in topic. Topics are declared.
- It does not bridge to networks outside the mesh, and it serves no inbound
  onion address. An operator can run the API behind Tor (see
  [Onion service](operator/onion.md)).

## Privacy the node keeps

The node's privacy job is three things:

1. Leak nothing extra. It carries data without reading it, keeps only the
   metadata the protocol needs, shows no internals on public routes, and
   defaults to the safe setting.
2. Provide access-control knobs: the `private` read gate, closed mesh and
   allowed peers, the unlisted flag, scoped content, peer-class policy and
   operator-only routes.
3. Enforce one invariant: data that entered through a closed network or a
   private peer class never leaves to a public peer class.

Anything that needs the meaning of the data is the application's.
