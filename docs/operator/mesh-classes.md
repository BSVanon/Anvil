# Peer classes

A peer class lets your node take in envelope data from a group of peers on
selected topics and, when configured, send selected envelope topics back.
Exposure controls whether data first received from the class may later leave
through a public mesh destination.

With no classes configured, no class topic policy applies. The origin floor
still protects data received through a closed mesh.

## Configuration

To close a mesh even with an empty member roster, set the following and
restart the node.

```toml
[mesh]
closed = true
```

The default is `false`. A non-empty `mesh.allowed_peers` also closes the mesh.
In either case the node admits only configured member and class identities
after the handshake. New gateway installs set `closed = true`. With that
setting, removing the final member leaves the mesh closed.

```toml
[[mesh.classes]]
name = "feed"                                        # your label, unique per node
peers = ["<66-hex identity>@wss://host/mesh", "<66-hex identity>"]
receive_topics = ["feed:", "anvil:catalog"]          # topic prefixes accepted from these peers
send_topics = ["app:"]                                # topic prefixes permitted to this class
send_deny_topics = ["app:private:"]                   # deny prefixes win
exposure = "private"                                  # must be explicitly set when send_topics is non-empty
rate_per_sec = 5                                     # per peer; 0 or omitted means 5
rate_burst = 50                                      # per peer; 0 or omitted means 50
```

You can declare more than one class. The rules, checked at start-up:
- `name`, `peers` and `receive_topics` are required. Names are unique, and an
  empty topic prefix is refused.
- `send_topics` and `send_deny_topics` are optional non-empty, whitespace-free
  prefix lists; deny prefixes win. A class with `send_topics` must explicitly
  choose `exposure = "private"` or `exposure = "public"`; otherwise omitted
  exposure defaults to `private`.
- Each entry in `peers` is a compressed identity public key in hex, optionally
  followed by `@` and a `wss://` dial URL. A peer with a URL is dialed like a
  seed. A peer without one is accepted when it connects to you.
- A peer belongs to at most one class, and never also to `mesh.allowed_peers`.
- Rates must be finite and not negative.
- Unknown keys inside a class are refused, so a typo can't silently drop a
  setting.

Like other settings, classes can be changed with `sudo anvil config set` or the
admin API. A class change applies on restart.

## What the node does with class peers

**Admission.** Class peers are admitted by identity, in addition to
`allowed_peers`. A mesh closed by `mesh.closed` or a non-empty `allowed_peers`
admits only member and class peers. Class peers don't count against the
connection cap.

**What it sends them:** the control frames a connection needs:
- the handshake;
- an interest announcement equal to that class's `receive_topics`;
- catch-up requests for those topics;
- keepalives;
- pushed envelopes and catch-up responses whose topics match `send_topics`
  and do not match `send_deny_topics`, subject to the exposure rules below.

**What it never sends them:**
- SHIP records;
- slash warnings;
- messages;
- home records;
- ACME traffic.

Heartbeats are envelopes and follow the same class topic policy and existing
unlisted-member restriction. A class with no `send_topics` receives no
application frame.

**What it accepts from them:**
- An envelope whose topic matches one of the class's `receive_topics` prefixes
  is ingested, within the class's per-peer rate.
- Anything else is dropped and counted against the class.

## Exposure and envelope egress

The node records an envelope's source when it first accepts it. The first copy
wins, and the recorded egress floor does not change if a class is later
renamed, removed, or switched between private and public.

| First accepted from | May go to members | May go to a private class | May go to an open peer or public class |
|---|---:|---:|---:|
| This node's API or the node itself | yes | yes, by topic policy | yes, by existing gates and topic policy |
| An ordinary open peer | yes | yes, by topic policy | yes, by existing gates and topic policy |
| A public class | yes | yes, by topic policy | yes, by existing gates and topic policy |
| An allowed peer or any peer in a closed mesh | yes | yes, by topic policy | no |
| A private class | yes | yes, by topic policy | no |

The `private` and `no_gossip` envelope flags, unlisted routing, admission,
class rate limits, and every other existing send gate still apply. Catch-up is
filtered before its page and cursor are computed, so a public requester is not
given a cursor for protected data.

This floor is enforced on mesh egress: push, heartbeat metadata, and catch-up.
Canonical public GASP replies also apply the recorded arrival floor to exact
outputs and their parents. Member GASP routes can return protected outputs only
after authenticating an identity that the receiving node lists in
`allowed_peers`.

That transport filtering does not make the public HTTP reads private.
`/lookup`, `/overlay/query`, and `/data` answer from what the node stores,
regardless of how it arrived. A `private` envelope remains unavailable through
`/data`, and an operator can separately limit what a lookup service indexes and
therefore returns.

## Public topology

One publication decision covers every public topology surface. The node must
be open and listed, and an identity must be unclassified or in a class with
`exposure = "public"` and not unlisted. It governs `/mesh/nodes`,
`/mesh/status`, `/status`, `/stats`, `/.well-known/anvil`, `/overlay/lookup`,
peer-exchange candidate and SHIP counts, slash warnings, recent connections,
and `mesh:heartbeat` reads through `/data`, `/topics`,
`/topics/mesh:heartbeat` and `/data/subscribe`. Heartbeats learned through a
protected path are withheld; this node's own heartbeat remains visible as
self-advertisement. In closed or locally unlisted mode the public peer and
directory counts are zero and no peer list is published. The authenticated
`GET /admin/node` and `anvil info` operator views still include every connected
peer and recent connection.

Envelopes stored before this upgrade have no trustworthy source record and are
treated as protected. They remain available to members and private classes,
but are not pushed or served in catch-up to open peers or public classes.
Immediately after the upgrade, heartbeats list only topics holding data that
may go public, so they may list fewer topics until new public data arrives.

If you relay another network's public feed through a class and intend that
feed to continue to public peers, set `exposure = "public"`. The default is
private, so omitting it protects data first received through that class.

This release enforces the closed-data floor for gossip envelopes, SHIP
directory sync and forwarding, messagebox forwarding and relay, dormant mesh
transactions, peer-exchange candidates, and public GASP/SLAP replies. Named
peers synchronize protected GASP/SLAP outputs through the authenticated member
routes; a peer that lacks those routes receives public outputs through the
canonical routes until it upgrades. ACME challenges, slash warnings, and
private-home records retain their existing member-only or non-relaying
boundaries.

An untagged pre-upgrade SHIP entry is withheld from open peers until its first
post-upgrade arrival records a floor, normally within the 45-minute
re-announcement interval; entries never re-announced are pruned after six
hours. For the same SHIP identity and domain, a public arrival promotes a
protected entry, while a protected arrival never downgrades a public entry.
A message received from a member is not forwarded or relayed to an open
peer, even when that peer is advertised as the recipient's home.

Origin tags are local metadata and never cross the wire. During a rolling
upgrade, a v3.8.0 node can still relay protected data under its old rules.
For a closed mesh or private class, upgrade or remove public bridges first.

## Things to know

- **Choose prefixes narrowly.** A prefix such as `feed:` admits every topic that
  starts with it. List the topics you actually want.
- **The rate limit is per peer.** Several peers in one class each get their own
  `rate_per_sec` and `rate_burst`.
- **Classes and unlisted are independent.** An unlisted node can still have
  classes. Unlisted hides the node's presence, not the data it relays. See
  [Unlisted nodes](../MESH_PEERING.md#unlisted-nodes).
