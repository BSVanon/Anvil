# Anvil v3.9.0 release notes

## New

- The authenticated doctor route returns a typed, privacy-bounded result for every operator check with CLI parity.
- Nodes can host declarative overlay topics from their data directory. The
  operator CLI and admin API install, list, check, remove, reindex, and prune
  declarations. A declaration has a SHA-256 fingerprint and is applied at
  restart.
- Gateway peers can use TLS at `wss://<api_host>/mesh` on the gateway 443
  listener.
- Operators can pin a gateway site to a tracked sequence or outpoint. An
  unproven pin fails closed instead of serving the newest version.
- Signed-release discovery can scan the chain for the newest valid stable
  release. The compiled release key remains the trust anchor.
- The always-installed root update timer can follow a desired on/off and delay
  policy set through `anvil upgrade auto` or the operator API.

## Changed

- Automatic release delays now count from the later of publication and the
  time this host first saw the release, so a provider time cannot shorten the
  configured delay.
- Chain discovery now reports an incomplete scan and the page, entry, or
  candidate bound that stopped it, including in automatic-update status.
- Equal-time automatic-update policies now prefer off. After an off request is
  accepted, an automatic run stages and backs up first, then holds every node's
  desired-state lock across its final policy read and binary rename. It stops
  if policy is off; a request concurrent with the rename returns afterward and
  that run finishes its restart, health-check, and rollback work.
- Automatic-update migration records a root install marker. If an older release
  later removes marked scheduler units, re-upgrade writes every recognized node
  off newer than existing policy, including nodes deployed while rolled back.
  An unmarked fresh partial install still preserves valid policy.
- Root recognizes node units only when their complete effective identity,
  commands, capability set, and sandbox match a rendered release shape. The
  scheduler service runs as root with root's full authority, as before v3.9.0;
  a capability bounding set on it is not judged, since it can only remove
  authority. An added command, identity, environment, filesystem, mount, or
  ambient-capability authority still makes it unrecognized. Unit snapshots,
  staging writes, and daemon-readable records now fail closed across mid-check
  changes, links, unreadable inputs, and untrusted message text.
- The new binary's `doctor --yes` repairs historical node unit files before
  automatic-update recognition, independent of the deploy install directory,
  then reloads systemd. The loaded unit is recognized immediately; the running
  node adopts the rewritten hook, `PrivateTmp`, and capability settings at its
  next restart. Scheduler-wide vendor hardening may tighten `ProtectHome`,
  `PrivateTmp`, and `NoNewPrivileges`, while filesystem mounts and
  `ProtectSystem` remain exact.
- Declared-topic refusal reports now include a bounded grammar location through
  topic checks, installs, and the admin API, without filesystem paths.
- The three previously compiled-in trading topics now run from declarations.
  Existing data directories seed and reindex them on their first v3.9.0 boot;
  fresh installations do not add them.
- The five canonical built-in topics remain built in, but
  `overlay.builtin_topics` can disable any of them.
- Declared-topic admission and lookup use bounded script, capture, index,
  query, disk, and answer budgets. `overlay.topic_max_bytes` defaults to
  256 MiB per declared topic.
- A declared lookup namespace is current only after a completed seed or
  reindex. Each canonical submit, GASP graph commit, or advertisement sync is
  one attempt with a unique token. Before storage changes, the node records an
  intent with that token. A completed index change retires only the matching
  transition kind, transaction, and attempt; an error or recovered panic
  reconciles only that attempt. Concurrent attempts for the same transaction
  and other transactions at the same outpoint preserve separately owned intents.
- If an attempt returns with an index change unfinished, the namespace is
  marked for reindex before its record is deleted. A process stop instead leaves
  the durable record, and boot marks its namespace and reports
  `reindex_suggested` without stopping serving or admission. This includes a
  stop after intent creation but before storage changed.
  A completed `anvil topic reindex MANAGER` clears the warning and pending
  intents. Ordinary returned errors and recovered panics retire the corresponding
  attempt record before returning.
- Mesh peer classes now have `send_topics`, `send_deny_topics`, and
  `exposure`. A class that receives sent data must explicitly choose
  `private` or `public`; a class without a send policy sends no application
  data.
- Public topology routes and advertised peer counts include only peers the
  operator publishes: the node is open, the peer is unclassified or in a
  public class, and neither side is unlisted. Closed nodes report zero.
- On a closed or unlisted node, public `/status` reports `peers` 0; monitoring
  that needs connected-peer state should use `/admin/node` or `anvil info`.
- Public recent-connection history no longer shows unauthenticated attempts or
  the historical peer count.
- A local provenance floor keeps data received through a closed network or
  private class from public envelope push, catch-up, SHIP, messagebox,
  transaction relay, peer exchange, ACME proof replication, and public
  GASP/SLAP replies. Provenance stays local and does not change the mesh wire.
  Named peers use authenticated member GASP routes for protected outputs.
- `GET /admin/node` and `anvil info` expose aggregate
  `withheld_sends` counts per family. They count per-item privacy refusals,
  not membership or individual peer detail.
- Gateway TLS mesh routing accepts only the API host's matching TLS name,
  rejects HTTP/2 on that route, and bounds unauthenticated connections.
- Operational values that were fixed are now bounded settings. They cover BSV
  timeouts, gateway rate/cache/index limits, content, mesh-bond, spent-status,
  broadcast, API, and content-source limits. See
  [Settings](settings.md).
- `bsv.default_seeds` now controls use of the default header peers; it defaults
  to true. Go, wallet-toolbox, middleware, and go-sdk dependencies are updated.
- BRC-31 session and request handling, declared-topic JSON handling, prune and
  index cleanup, and release/update unit checks are hardened.
- Declared-topic member matching is exact by default. A declaration can use
  `case_fold` as a compatibility mode.

## Fixed

- A damaged stored record no longer stops a node from starting. Each boot pass
  over stored data skips a record it can't read, keeps booting, and logs how
  many it skipped (`skipped_records`). A skipped record is never served
  publicly. Once node sizes are built, a peer that asks for such a record gets
  a permanent refusal (HTTP 410). A syncing peer then skips it, moves on, and
  counts the skip.
- A named peer that supports the member route synchronizes protected outputs
  without making them public. A peer that does not support it uses the public
  route for public outputs.
- Gateway-site parse failures and invalid pins retain the last good sites list
  and use stable operator errors.
- Release discovery rejects bad signatures and conflicting highest manifests.
  Automatic updates accept only the root-managed unit and trusted path.

## Upgrade and downgrade notes

- A named peer that is still on v3.8.0 receives only public outputs until it
  upgrades.
- A v3.8.0 downgrade serves every output publicly because v3.8.0 has no
  provenance gate.
- A symlinked topics directory is refused.
- After a downgrade to v3.8.0, the three previously compiled-in trading-topic
  lookups show the data they held at the moment of the v3.9.0 upgrade. No
  operator action is required for the downgrade.
- Topic prune keeps transaction data.
- In a privacy-bounded topology, upgrade public bridges first. A v3.8.0 bridge
  relays under its old rules for envelope push and pull, SHIP, messagebox,
  transaction relay, peer exchange, ACME, and canonical GASP.
- Operators can see aggregate `withheld_sends` counts per family in
  `GET /admin/node` and `anvil info`.
- Switch a gateway peer from `ws://<host>:8333` to
  `wss://<api_host>/mesh` only after both sides run v3.9.0. Then set
  `node.listen = ""`, restart, and turn off the plaintext listener.
- A declaration edit or removal takes effect only after restart. Compare the
  fingerprint on each node before treating two hosts as equivalent.

