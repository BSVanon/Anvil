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
`anvil topic list|check|add|remove|reindex|prune` or
`GET /admin/topics`; `PUT|DELETE /admin/topics/{manager}`. `overlay.builtin_topics` selects the five
built-in topics; `overlay.topic_max_bytes` caps both the declared index and the stored outputs plus their BEEF; at or over a cap the topic refuses new admissions.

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
`GET /admin/doctor` report health. Use `anvil config show|get|set|unset`
or `GET|PATCH /admin/settings` for settings. Auto-update policy is
`anvil upgrade auto on|off|status` or `GET|PATCH /admin/upgrade`.
`upgrade.discovery` selects `hosted_then_chain` (default), `hosted`, or
`chain`; chain results still need the compiled release-key signature.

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
