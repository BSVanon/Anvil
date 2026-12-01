# Receive-only peer classes

A peer class lets your node **take in** data from a group of peers on topics you
choose, while sending that group **nothing** of yours. Use it to follow another
network's public feeds without joining that network or exposing your own
traffic to it.

With no classes configured, the node behaves exactly as before, in both open
and closed mode.

## Configuration

```toml
[[mesh.classes]]
name = "feed"                                        # your label, unique per node
peers = ["<66-hex identity>@wss://host/mesh", "<66-hex identity>"]
receive_topics = ["tm_", "anvil:catalog"]            # topic prefixes accepted from these peers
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
`allowed_peers`. On a closed node, the set of peers allowed in is
`allowed_peers` plus every class peer. Class peers don't count against the
connection cap.

**What it sends them:** only the control frames a connection needs:
- the handshake;
- an interest announcement equal to that class's `receive_topics`;
- catch-up requests for those topics;
- keepalives.

**What it never sends them:**
- envelopes and catch-up responses;
- SHIP records;
- heartbeats;
- slash warnings;
- messages;
- home records;
- ACME traffic.

`send_topics`, `send_deny_topics`, and `exposure` are read and validated in
this release, but exposure changes nothing yet: data ingested from any class
still reaches open peers as in v3.8.0.

**What it accepts from them:**
- An envelope whose topic matches one of the class's `receive_topics` prefixes
  is ingested, within the class's per-peer rate.
- Anything else is dropped and counted against the class.
- Once ingested, an envelope is ordinary data on your node. It reaches your
  members and open peers under the normal mesh rules.

## Things to know

- **A class is receive-only.** Nothing of yours, including data your node
  learned elsewhere, is sent to a class peer. A future release may add a send
  policy for classes; until then, a peer you want to exchange data with in both
  directions belongs in `allowed_peers` or open peering.
- **Choose prefixes narrowly.** A prefix such as `tm_` admits every topic that
  starts with it. List the topics you actually want.
- **The rate limit is per peer.** Several peers in one class each get their own
  `rate_per_sec` and `rate_burst`.
- **Classes and unlisted are independent.** An unlisted node can still have
  classes. Unlisted hides the node's presence, not the data it relays. See
  [Unlisted nodes](../MESH_PEERING.md#unlisted-nodes).
