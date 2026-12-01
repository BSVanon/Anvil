# Building on Anvil

An Anvil-Mesh node is **transport** for BSV apps. It moves, stores, verifies and
serves what apps send it. Everything that depends on what your data means
belongs in your app: business rules, user interface, encryption, who sees what.

Anyone can run a node, so a node never gets one app's features. It offers generic primitives that any app can combine.
This page maps those primitives, says which ones operators control, and shows
where the privacy line sits.

For a first working publish, start with [Add Your App To The Mesh](ADD_YOUR_APP.md).
For every route and field, see the [API Reference](API_REFERENCE.md).

## The nine primitive families

| # | Family | What a node gives you | Start here |
|---|---|---|---|
| 1 | **Chain access** | Broadcast that is safe to repeat, BEEF proofs, transaction status with confirmations, verified spent status, block headers in chaintracks-compatible form | `POST /broadcast`, `GET /tx/{txid}/beef`, `GET /tx/{txid}/status`, `GET /tx/{txid}/{vout}/spent`, `/chaintracks/v2`, `/headers/range` |
| 2 | **Overlay hosting** | SHIP/SLAP discovery, topic admission and lookup, GASP sync between nodes | `POST /submit`, `POST /lookup`, `GET /listTopicManagers` |
| 3 | **Messaging** | BRC-33 message boxes between identities, with live delivery | `/sendMessage`, `/listMessages`, `/acknowledgeMessage`, `/messages/subscribe` |
| 4 | **Data gossip** | Signed envelopes by topic, with a TTL, relayed across the mesh, plus a `private` read gate | `POST /data`, `GET /data`, `GET /data/subscribe` |
| 5 | **Content serving** | Raw output content and tracked inscription locations, from public sources or the operator's own transaction folder | `GET /content/{txid}_{vout}`, `GET /content/{origin}?seq=N` |
| 6 | **Payment for node services** | x402 and BRC-121, so a node can charge for its own routes | `/.well-known/x402`, [Payments](PAYMENTS.md) |
| 7 | **Auth** | BRC-31 mutual authentication, the operator token, operator identity keys, app tokens | `/.well-known/auth`, [Payments](PAYMENTS.md) |
| 8 | **Mesh** | Peering, open or closed networks, allowed and bonded peers, peer classes with envelope topic policy, unlisted nodes | [Mesh Peering](MESH_PEERING.md) |
| 9 | **Operations** | Install, signed upgrades, doctor and health, settings, an operator admin API | `GET /status`, [operator docs](operator/) |

Families 1 to 5 are what your app calls. Families 6 to 9 are mostly set by the
node's operator. Your app reads their effect, for example a price in the x402
menu or a node missing from a public list.

## Want X? Use Y

| You want to… | Use |
|---|---|
| Broadcast a transaction and learn whether the network has it | `POST /broadcast?arc=true` with BEEF, then read `status`. Resubmitting the same transaction is safe: an already-accepted one comes back with `arc.already_known=true`. Treat `queued` as "check again", not as a rejection. |
| Know whether a transaction is mined, and how deep | `GET /tx/{txid}/status` |
| Hand a counterparty an SPV proof | `GET /tx/{txid}/beef`, with headers from `/chaintracks/v2` or `/headers/range` to check merkle roots |
| Point a BRC-100 wallet or SDK at a header source | The chaintracks-compatible routes (`/getPresentHeight`, `/findHeaderHexForHeight`, `/chaintracks/v2/...`) |
| Know whether an output is spent | `GET /tx/{txid}/{vout}/spent`. A `spent` answer is script-verified. An `unspent` answer means two providers agreed at `checked_at`; nobody can prove an absence, so recheck before final settlement. |
| Keep on-chain app state that others can find | An overlay topic: `POST /submit` to admit, `POST /lookup` to query |
| Share signed off-chain data by topic | A data envelope: `POST /data`, read with `GET /data?topic=` |
| Push live updates to clients | `GET /data/subscribe?topic=` (SSE) |
| Message a specific identity | The BRC-33 message box, authenticated with BRC-31. Encrypt the body yourself. |
| Keep an envelope readable only by the node's operator | The `private` envelope flag. Encrypt it too if the operator shouldn't read it. |
| Serve inscription or output bytes | `GET /content/...` |
| Describe your topic to other builders | A durable `meta:<topic>` envelope ([Topic Metadata Convention](API_REFERENCE.md#topic-metadata-convention)) |
| Run a private network of nodes | Operator config: closed mesh, `allowed_peers`, and `unlisted` ([Mesh Peering](MESH_PEERING.md)) |
| Take in another network's data without sending it yours | Operator config: a peer class with `send_topics` omitted ([Peer classes](operator/mesh-classes.md)) |
| Change a node setting without editing files | `anvil config set`, or the operator admin API |

## What operators set and what apps build

| The operator sets (config, one node at a time) | Your app builds (on top of any node) |
|---|---|
| Whether content serving is `all`, `scoped` or `off` | What content to publish, and where |
| Prices for the node's own routes (x402, BRC-121) | Payment for your app's goods and services, built with chain access |
| Open or closed mesh, allowed peers, bonds, peer classes, unlisted | Which nodes your app talks to, and failover between them |
| The operator token and operator identity keys | Your users' identities and your app's sign-in |
| Which upstream providers the node uses | How your app reacts to `queued`, `unknown` and retry answers |
| Message box quotas and rate limits | Message formats, encryption, and who your users can reach |

**Don't assume a feature is on.** Read `GET /status` and `GET /.well-known/anvil`
for what a node offers, and `GET /.well-known/x402` for what it charges. Two
nodes on the same release can be configured differently.

## The privacy boundary

BSV is a public ledger. Privacy on it depends on what your users reveal and how
your app handles keys and coins. The node can't decide that for you, so its
privacy job is exactly three things:

1. **It leaks nothing extra.**
   - It carries your data without reading it.
   - It keeps only the metadata the protocol needs.
   - It doesn't publish internal paths, raw errors, or peer and member lists the operator hasn't published.
   - Its defaults are the safe setting.
2. **It gives operators access-control knobs:**
   - the `private` read gate;
   - closed mesh and allowed peers;
   - the unlisted flag;
   - scoped content;
   - peer classes;
   - operator-only routes.
3. **It enforces one transport rule:** data that entered through a closed
   network or a private peer class never leaves to a public peer.

Everything else is your app's:
- **End-to-end encryption.** The node carries ciphertext.
- **What your users reveal, and to whom.**
- **Member-list policy** for any group your app runs.
- **Wallet hygiene**, such as address reuse and linking coins.
- **Anything that needs the meaning of the data.**

## Asking for a change to the node

A change lands in the node only when it is a missing **generic primitive**:
- any app on any node could want it;
- apps can't build it from the existing primitives;
- it fits a generic route, setting or mechanism, not one app's shape.

Every request gets one of four answers:
- **build it**, as the general mechanism;
- **it's already possible**, with the exact config or call;
- **build it in your app**, with the primitive to build on;
- **no**, with a one-line reason: out of scope, unsafe, or against the BRC standards.

Requests that name a particular app or network, encode business rules, or need
the node to understand your data are app work.

## Where to go next

- [Add Your App To The Mesh](ADD_YOUR_APP.md): the shortest path to a first publish.
- [App Integration Guide](APP_INTEGRATION.md): the envelope protocol in full.
- [API Reference](API_REFERENCE.md): every route, response shape and error code.
- [Payments](PAYMENTS.md): bearer auth, x402, BRC-121 and app tokens.
- [Verify](VERIFY.md): checking what a node tells you.
- [Mesh Peering](MESH_PEERING.md): how nodes connect, for operators and the curious.
