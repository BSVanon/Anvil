# Mesh Peering

Anvil nodes discover each other via overlay (SHIP) registration and gossip.

## Seed peers

Configure seed peers in `[mesh]` to connect to existing nodes:

```toml
[mesh]
seeds = ["wss://node.example.com/mesh"]
```

Seed connections auto-reconnect on disconnect (30-second retry loop). A seed
that authenticates as the local node is closed before any topic or overlay
announcement is sent; its reconnect loop then stops for the lifetime of the
process. This makes an accidental self-seed harmless after one diagnostic dial.

## Peer exchange

Peer exchange is enabled by default. A node places a verified `mesh_url` in its
signed `mesh:heartbeat` envelope. Heartbeats already propagate across multiple
mesh hops and are validated against the publisher identity, so another node can
learn the address without a new wire message. Older nodes ignore the field.

In open mode, a node with `[node] public_url` derives a WebSocket address and
verifies it with a 10-second WebSocket plus BRC-31 handshake back to itself. For
the common nginx layout, `https://node.example` is tried first as
`wss://node.example/mesh`, which proxies to the mesh listener at
`127.0.0.1:8333`. A direct address using the configured mesh listen port is the
fallback. Only an address whose handshake reveals this node's identity is
advertised. Verification repeats every six hours; a failed recheck immediately
removes the derived address until a retry succeeds.

An explicit `advertise_url` is advertised as configured. Its self-check is
diagnostic: failure logs a warning but does not remove the operator-supplied
address. URLs are limited to 512 bytes and must use `ws://` or `wss://` with a
host and no userinfo, query, or fragment.

Learned peers are considered every 30 seconds. At most two are dialed per tick,
and no more than `max_exchange_peers` learned connections are kept. Each dial
has a 10-second timeout, must authenticate as the identity that advertised it,
and still passes the normal bond and `allowed_peers` gates. Failures use
per-candidate exponential backoff. An identity mismatch is closed before any
announcement and suppressed for six hours.

Open-mode exchange dials reject loopback, private, link-local, CGNAT,
multicast, unspecified, and `0.0.0.0/8` destinations at the connected socket,
after DNS resolution. This prevents DNS rebinding from reaching internal
addresses. Configured seeds are never replaced by learned records and do not
count toward the exchange connection cap.

```toml
[mesh]
peer_exchange = true       # default; master switch for advertising and dialing
advertise_url = ""         # optional explicit ws:// or wss:// address
max_exchange_peers = 8     # default; 0..64, with 0 meaning advertise only
```

Anyone who can read the `mesh:heartbeat` topic can read its `mesh_url`. Do not
advertise an address that is intended to remain confidential.

## Unlisted nodes

Set `unlisted = true` when this node should remain out of public mesh presence
records while continuing to communicate with explicitly allowed members:

```toml
[mesh]
unlisted = true
allowed_peers = ["02...member-identity-key..."]
```

Current receivers retain recently observed unlisted identities for 12 hours so
records learned before a disconnect remain suppressed. The retained
disconnected history is capped at 4,096 identities; connected unlisted peers are
never evicted to satisfy that cap. A residual limit remains: more than 4,096
distinct identities churning within the 12-hour TTL can evict the oldest
disconnected entry, which may make that identity visible again until it
reconnects and announces the flag.

`unlisted` suppresses mesh presence, not relayed data. Three limits are
operator responsibilities:

- canonical on-chain SHIP/SLAP advertisements are public chain data; when a
  listed node becomes unlisted, revoke its existing advertisements according
  to the protocol;
- presence records published while the node was listed remain on other nodes
  until their normal TTL expires;
- API-posted envelopes signed with the node identity reveal that identity, so
  application data that needs a separate identity must be signed with an
  application key.

## Peer classes

A peer class admits a named group of peers whose envelopes your node accepts on
chosen topic prefixes, at a per-peer rate. Optional send prefixes permit
selected envelopes and catch-up responses back to the class; exposure protects
data first received through a closed mesh or private class from public egress.
Class peers are exempt from the connection cap. See
[Peer classes](operator/mesh-classes.md).

For a rolling v3.9.0 upgrade in a privacy-bounded topology, upgrade the public
bridges before the private side. A v3.8.0 node does not retain the new ingress
provenance and continues to relay under its older rules, so leaving an old
bridge at the public boundary can defeat the intended floor. This ordering
applies to envelope push and catch-up pull, SHIP selection, messagebox relay,
transaction relay, peer exchange, ACME proof replication, and canonical public
GASP serving. Complete the private-side upgrade only after every public bridge
that can receive those families is on v3.9.0 or later.

Public topology uses the same publication decision everywhere. The node must
be open and listed, and an identity must be unclassified or belong to a class
with public exposure and not be unlisted. The decision covers `/mesh/nodes`,
`/mesh/status`, `/status`, `/stats`, `/.well-known/anvil`, `/overlay/lookup`,
peer-exchange candidate and SHIP counts, slash warnings, recent connections,
and `mesh:heartbeat` reads on `/data`, `/topics`,
`/topics/mesh:heartbeat` and `/data/subscribe`. A heartbeat received through a
protected path is not public; the node's own heartbeat remains visible as
self-advertisement. A closed or locally unlisted node publishes no peer list
and reports public topology counts of zero. The authenticated `/admin/node`
and `anvil info` operator views retain every peer and recent connection.

## Connection cap

```toml
[mesh]
max_peers = 64   # default; cap on authenticated mesh peers
```

`max_peers` bounds how many peers — inbound or outbound, combined — this
node will keep authenticated at once. Without it, open mode has no ceiling
on authenticated connections: each one costs a goroutine, a socket, and
receive buffer regardless of the per-connection send-side budgets already in
place, so enough distinct identities can still grow unbounded. 64 is sized
for small operator-run boxes ($5-10/mo) that need to stay reachable as the
wider mesh scales past 50 nodes — generous headroom above any legitimate
mesh size today, while keeping the worst case a small, fixed multiple of one
connection's cost rather than unbounded. Must be a positive number;
`max_peers = 0` is a configuration error, not "unlimited."

A new peer over the cap is refused right after authentication, with a clean
close logged on this node (reason `mesh_full` in
`<data_dir>/mesh/connections.jsonl`); it is never accepted and then dropped,
and peer-exchange dialing (above) will not knowingly dial past the cap
either. `GET /mesh/status` reports the configured cap, how many peers
currently count against it, and the cumulative refusal count under
`mesh.peer_cap`.

Three kinds of peer are exempt and do not count toward `max_peers`, because
each is already a deliberate, bounded admission decision of its own:

- configured `[mesh] seeds`, including one that reconnects to this node
  inbound;
- every admitted peer in closed mode, which restricts connections to
  configured member and class identities;
- a peer admitted under `[mesh] min_bond_sats` with a positive verified bond.

## Duplicate connections

Current nodes advertise exact-connection removal support in their topic
declaration. Once both identities support it, only one live connection is
retained per remote identity. When two nodes dial each other, both retain the
same physical connection: the one dialed by the node whose lowercase compressed
identity-key hex sorts first. A configured-seed connection is preferred over a
learned exchange connection for the same identity. Otherwise, when two URLs
lead to the same identity from one side, the existing connection wins. The
exception is a same-direction connection that has received no frame for more
than 150 seconds: after the newcomer passes identity, allowlist, and bond
checks, it replaces the silent connection. The loser is closed with reason
`duplicate_connection`, and topic interests are re-announced on the retained
connection.

During a rolling upgrade, a current node does not close a reciprocal socket to
a peer that has not advertised exact-removal support. Both sockets remain open,
but application fan-out uses one preferred connection. This avoids triggering
the removal bug in older peers. Seed loops remember the identity behind an
endpoint and do not redial while that identity is already connected in either
direction. If a seed-loop-owned connection to a peer without exact-removal
support drops for a reason other than duplicate, self, or identity mismatch,
the loop redials that endpoint once even when another socket for the identity
is still open, then resumes normal identity-based suppression. A current node
keeps two connections to an older peer that also seeds it, so the peer count
shows two connections for that peer until both nodes have upgraded.

## Bonds

Nodes can require a minimum bond before accepting mesh peers. A bond is BSV locked at the peer's identity address — verified via WhatsOnChain UTXO lookup.

```toml
[mesh]
min_bond_sats = 10000
```

This prevents spam peering and ensures operators have economic skin in the
game. Identity, allowlist, and bond checks all complete before a connection is
admitted, its pre-authentication frame limit is raised, or any interests, SHIP
directory, catch-up request, envelope, transaction, slash warning, or message
forward is sent to it. Bond verification results are cached for 1 hour
(successes only — transient failures retry immediately).

When `min_bond_sats = 0` (default), any authenticated peer can join the mesh.

### Enforcement and slashing

Misbehaving peers receive `slash_warning` gossip messages with a **48-hour grace period**:

| Offense | Severity | Trigger |
|---------|----------|---------|
| Double-publish (3+ conflicting payloads) | 100% | Immediate after 2+ unique reporters |
| Gossip spam (sustained rate violation) | 25% | 3 warnings from 2+ unique reporters in 48h |
| Bad SPV proofs | 50% | Manual report with proof |

Enforcement is currently **soft-slash** — the offending peer is disconnected and deregistered from the overlay. On-chain bond redistribution to remaining peers is planned for v2.

Gossip rate limits are loose (30 envelopes/sec per peer, burst 100) — designed to protect nodes without punishing fast publishers or reconnection bursts.

If you run a fast local publisher on the same node, exempt its pubkey from double-publish slashing:

```toml
[mesh]
local_pubkeys = ["02...your-app-pubkey..."]
```

Recent peer connect/disconnect events are written to `<data_dir>/mesh/connections.jsonl` (default `/var/lib/anvil/mesh/connections.jsonl`). The file is capped by `mesh.connection_log_max_bytes` (default 8 MiB): past the cap it is renamed to `connections.jsonl.1`, replacing any older one, so the log holds at most about twice the cap (a larger file left by an earlier release is cut to its last `cap` bytes on the first write); `0` stops file writes and leaves any existing file in place. See [settings](operator/settings.md) for the failure cases.

## Node names

Each node advertises its name via overlay gossip. Set `name` in `[node]`:

```toml
[node]
name = "my-anvil-node"
```

Other nodes in the mesh will see this name in their Explorer and overlay lookups.

## Public URL

For your node to be discoverable by others with a reachable address, set `public_url`:

```toml
[node]
public_url = "https://my-node.example.com"
```

Without this, the overlay registers the bind address (e.g., `0.0.0.0:8333`) which isn't reachable from outside. `public_url` is optional — the node works without it, but won't be reachable for direct API calls from other Explorers.

## Closed-network mode

Mesh gossip and overlay federation are separate layers, so a fully closed node
configures both allowlists:

```toml
[mesh]
allowed_peers = ["02...peer-identity-key..."]

[overlay]
named_peers = ["https://overlay-a.internal", "https://overlay-b.internal"]
```

`[mesh] allowed_peers` contains compressed identity public keys for member
peers. The mesh is closed when `closed = true` or `allowed_peers` is non-empty.
In closed mode, inbound and outbound peers must match a member or class
identity. Other peers are dropped after the BRC-31 handshake, before their
application messages are processed. With `closed = false` and an empty list,
peering is open and bond rules still apply. New gateway installs write
`closed = true`, including installs with an empty member list.

`mesh.closed` governs mesh admission only. Overlay federation follows
`node.public_url` and `overlay.named_peers`.

Closed-network mode never derives a mesh advertisement from `public_url`; set
`advertise_url` explicitly if peers should learn one. Learned URLs are dialed
only when the signed advertising identity is in `allowed_peers`. Private
addresses are permitted for those allowlisted identities. Setting
`peer_exchange = false` disables both advertising and learned dialing without
changing configured seed maintenance.

`[overlay] named_peers` contains overlay base URLs. When it is non-empty, GASP
sync for every hosted topic, federated lookup, submit propagation, and SHIP/SLAP
resolution use only those URLs. The configured public trackers and built-in
tracker defaults are not consulted, `public_url` is not required, and the node
does not publish its own SHIP/SLAP advertisements. The built-in header-fallback
peer is also suppressed; explicitly configured `[bsv] header_fallback_peers`
still apply.

Named-peer GASP sync authenticates with the node wallet and calls the peer's
`/member/requestSyncResponse` and `/member/requestForeignGASPNode` routes. The
peer admits that identity only when it appears in the peer's
`[mesh] allowed_peers`. A peer that does not implement the member routes may
return 404, in which case that run retries the canonical GASP routes for rolling
upgrade compatibility. Authentication and membership refusals never fall back:
401 is recorded as `ERR_GASP_MEMBER_UNAUTHORIZED` and 403 as
`ERR_GASP_MEMBER_FORBIDDEN`. `anvil doctor` reports the peer URL and stable code
through its authenticated operator probe; public `/status` does not expose
per-peer URLs or refusal details.

Canonical public GASP replies filter exact outputs and their parents according
to the route through which the output first arrived. Member GASP returns
protected outputs only to an authenticated identity in `allowed_peers`. This
transport boundary does not filter the public HTTP reads `/lookup`,
`/overlay/query`, or `/data`: they answer from what the node stores regardless
of arrival route, unless an envelope is `private` or the operator limits what
a lookup service indexes.

Configure both lists together. A non-empty `named_peers` with an empty
`allowed_peers` is accepted for rolling configuration changes, but startup and
`anvil doctor` and the authenticated admin API warn that named peers cannot
receive protected outputs. Public `/status` does not reveal this membership
configuration.

`allowed_peers` bounds which identities can be reached, but it does not narrow
message forwarding among those admitted peers. Use `[messaging] forward_peers`
for that additional filter. When `[messaging] private_homes = true`, routing is
stricter again: a private claim is synchronized only over the retained,
admitted primary connection for an allowed identity. Pending inbound sockets,
unbound sockets, duplicate losers, and bond- or allowlist-rejected sockets
receive neither private-home control records nor message forwards. A claimed
recipient is forwarded only to private-home-capable peers that acknowledged the
current claim version, preferring ready named homes over the ready fallback set.

Peer exchange changes how an allowed connection is discovered, not these
admission or private-home rules. Its signed heartbeat may expose `mesh_url` to
anyone able to read `mesh:heartbeat`; private-home claims and acknowledgements
are never placed in heartbeat envelopes or the peer-exchange candidate table.
Disabling `peer_exchange` stops learned advertising and dialing, while private
home synchronization still runs on configured seeds and admitted inbound
connections. See [Messaging privacy](operator/messaging-privacy.md).

### Counting a closed network in the public mesh

A closed network (for example a set of gateways that peer only with each
other) can add its nodes to the public mesh count without opening up. Each node
keeps its closed members, joins the public mesh as an unlisted node through one
peer class, and sends an anonymous daily census tag. The public sees only
`private_count` and `private_nodes` (a tag that changes daily, plus the public
nodes it links to). It never sees the node's identity, name, address, version,
height or topics. Because the link set stays the same, observers can tell that
the same hidden node is still there from day to day.

Every node in the closed network must run v3.9.7 or later before any of them
gets the class. Older nodes relay protected data under their old rules.

```sh
sudo anvil config set mesh.unlisted=true
sudo anvil config set mesh.private_census=true     # the default; false opts out of the count
sudo anvil config set mesh.peer_exchange=false
sudo anvil config set 'mesh.classes=[{name="public-mesh", peers=["<public node key>@wss://<public host>/mesh"], receive_topics=["anvil:catalog"], send_topics=["anvil:catalog"], exposure="public"}]'
```

Restart the node afterwards. `mesh.classes` takes TOML inline tables. Through
`PATCH /admin/settings`, send it as a JSON array of objects. To count without
sharing any data, leave out `send_topics` and `exposure`.

`exposure` must be `"public"`. A private class may receive data that arrived
from the closed members, and a public node passes on whatever it receives. With
a public class, only envelopes this node accepted directly (for example through
its own `POST /data`) can cross. Copies that arrived from the closed members
cannot cross. Heartbeats are not sent unless `send_topics` covers them. Class
peers never receive SHIP records, messages, home records or ACME traffic.

The public node's operator can see each connected node's identity key and IP
address in their own operator views (`anvil info`, `GET /admin/node`).

## Overlay discovery

Nodes self-register on the `anvil:mainnet` overlay topic at startup. When two nodes connect via gossip, they exchange SHIP registrations — so every node learns about every other node in the mesh.

A SHIP registration from a peer is an unsigned claim. A peer's claim that
names one of this node's own keys (its node identity or a `mesh.local_pubkeys`
entry, in compressed or uncompressed form) is ignored: it is neither stored nor
forwarded. So is a peer's claim, under any key and on any topic, for this
node's own origin. The origin is compared normalized: scheme and host in lower
case, no trailing slash, no trailing dot on the host, an international host in
its ASCII (punycode) form, the port read as a number, default ports removed
(https 443, http 80). Such a
claim is dropped and not forwarded, and it never removes or replaces this
node's own entries. The node's own entries are kept while its configuration
names them: the 6 h expiry sweep skips them, and they are removed at boot only
when the configuration no longer names their domain, identity or topic (an
entry on a topic taken out of `overlay.topics` is retired at the next start; so
is a `self-registered` entry you sent through `POST /overlay/register` for this
node on a topic outside `overlay.topics`, at every start). A claim about
another identity and origin is kept as before; the signed heartbeat `api_url`
is what binds a node's `url` to its identity in `GET /mesh/nodes`.

Two consequences. A peer's SHIP claim for a key listed in this node's
`mesh.local_pubkeys` is refused even when that app is legitimately hosted on
another node: remove the key from `local_pubkeys` in that case. And own-key
claims stored before an upgrade are not purged; they are no longer refreshed
and expire within the 6 h SHIP TTL.

Two more. Two of an operator's own nodes behind one shared domain each refuse
the other's gossip claim for that domain: give each node its own domain. Listing
the peer on `/overlay/register` is only a stopgap: that entry is not renewed by
the peer's own gossip and expires with the 6 h SHIP TTL, so it has to be
registered again at least that often. And a `mesh.local_pubkeys` entry written
uncompressed now promotes at the public floor like its compressed form.

Each peer's inbound SHIP sync messages share a small per-peer budget, separate
from the general gossip rate limit above. A peer sending SHIP sync far faster
than a directory exchange ever needs has the excess dropped and counted
(never closed for this alone); the drop count is cumulative under
`activity.ship_sync_dropped` on `GET /mesh/status`.

The overlay lookup API shows all known peers:

```bash
curl http://localhost:9333/overlay/lookup?topic=anvil:mainnet
```

### Federation directory + heartbeat health (v2.1.0+)

For consumers that need a merged federation view, `GET /mesh/nodes`
combines SHIP registrations, live heartbeat envelopes, and direct peer
adjacency, with evidence flags per node.

Each node also publishes an `upstream_status` field on its `mesh:heartbeat`
envelope (and surfaces the same on `GET /mesh/status`):

```json
{
  "upstream_status": {
    "broadcast": "healthy" | "degraded" | "down",
    "headers_sync_lag_secs": 12
  }
}
```

Field names are capability-named (not implementation-named) so the
contract survives the future ARC → Arcade migration. Wallets use this
for federation-node failover decisions.

## Operator-declared custom capabilities (v2.1.0+)

Advertise services this node provides (AVOS oracle relays, custom data
feeds, etc.) via the config — they surface in `/.well-known/anvil`:

```toml
[[capabilities.custom]]
type = "avos-offer-oracle"
description = "MNEE ⇄ BSV oracle-attested swap"
oracle_pubkey = "02abc..."
mailbox = "avos.offer@node-identity"
access = "POST /sendMessage (messageBox: avos.offer)"
payment = "free"
```

Schema-less: fields pass through to the manifest as-is. Agents use this
to discover node-specific services without requiring a new well-known
file per service.

## TOML example (full mesh config)

```toml
[node]
name = "my-node"
listen = "0.0.0.0:8333"
api_listen = "0.0.0.0:9333"
public_url = "https://my-node.example.com"

[mesh]
seeds = ["wss://seed-node.example.com/mesh"]
peer_exchange = true
advertise_url = ""
max_exchange_peers = 8
max_peers = 64
min_bond_sats = 10000
local_pubkeys = ["02...optional-local-app-pubkey..."]

[overlay]
enabled = true
topics = ["anvil:mainnet"]
```
