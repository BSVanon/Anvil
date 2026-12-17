# Anvil v3.9.9 release notes

This release makes GASP catch-up sync work for every hosted app and declared topic, keeps `anvil upgrade` and
`anvil doctor` away from systemd units that are not Anvil nodes, and gives every inbox a default size cap. It adds no
new primitive family; the [contract](../V4_CONTRACT.md) still names the families.

## Read before you upgrade

- A node on v3.9.8 may upgrade straight to v3.9.9. A node on an older release should read the notes of each release in
  between: everything in them is included here.
- Upgrade with `sudo anvil upgrade`, one run per box, as always.
- **GASP now finds sync peers for every hosted topic.** Before, a public node discovered GASP peers only for `tm_ship`
  and `tm_slap`; every other topic logged `GASP sync topic ... peers=0`, so a node that was down while an output was
  submitted never caught up by sync. Now each node pulls each hosted topic from that topic's other SHIP-advertised hosts
  every `overlay.gasp_sync_interval_secs` (1800 by default). With the default `overlay.gasp_peers = "mesh"` it pulls
  only from hosts whose identity it knows through the mesh (a signed heartbeat or a live gossip peer). `"ship"` pulls
  from every SHIP-advertised host, as the reference overlay engine does; that can bring other operators' public topic
  data onto your node, up to each topic's `overlay.topic_max_bytes`, and a full topic refuses new submits with 507.
- **Inboxes are capped by default:** 5,000 messages and 64 MiB of message bodies per recipient, across all of its
  boxes. An inbox already over the cap keeps its messages; new sends to it answer 429 `ERR_INBOX_QUOTA_EXCEEDED` until
  acknowledgements or expiry (7 days by default) free room. Set `messaging.max_inbox_messages = 0` or
  `messaging.max_inbox_bytes = 0` to keep that dimension unlimited.
- **Units named `anvil-*` that are not nodes.** Before, any `/etc/systemd/system/anvil-*.service` that did not run the
  anvil binary (a certificate timer, for example) stopped `anvil upgrade` with `net settings: ... config path cannot be
  determined; pass --config`. Now `anvil upgrade` skips a unit that is clearly not a node (doctor's automatic-update
  check still lists it; see Known limits). A unit Anvil cannot classify, such as a node started through a wrapper script
  or `env`, or a program whose arguments mention anvil, still stops the command with the same message: pass `--config`,
  or rename the unit.

## Fixed

- **GASP peer discovery for app and declared topics.** Discovery follows the reference overlay engine: it asks
  `ls_ship` which hosts carry the topic and keeps every SHIP advertisement. A node also skips advertisements that carry
  its own identity key, so a node whose public URL changed doesn't sync with itself through its old URL.
- **Upgrade and doctor leave non-node units alone.** `anvil upgrade` (network settings for its own downloads, the
  restart plan, the legacy fallback) and `anvil doctor` (crash-loop, PrivateTmp and version remediation, header
  recovery) no longer stop, restart, health-check or add a drop-in to a unit that is clearly not a node. The check reads
  the unit's effective `ExecStart`, drop-ins included. A listed unit with no unit file (stale or not found) no longer
  stops the automatic-update preflight.

## Added

- **`overlay.gasp_peers`** chooses whom GASP pulls from: `mesh` (default) or `ship` (every SHIP-advertised host).

## Docs

- [Content serving](content-serving.md) gives the real order of the scoped allowlist: explicit `allow_origins`, then
  the effective explorer fallback origin, then tracked origins and gateway site roots. With
  `gateway.index_max_origins = 1` and no explicit `allow_origins`, the explorer fallback takes the only slot.
- The [API reference](../API_REFERENCE.md) says `?publisher=` applies to `/app/{name}` only, and that a failed catalog
  query answers differently: `/explorer` falls back to `api.explorer_origin` (or 404), `/app/{name}` answers 500
  `catalog query failed`.

## Config keys

| Key | Default | Applies | Meaning |
|---|---|---|---|
| `overlay.gasp_peers` (new) | `mesh` | restart | `mesh`: pull only from SHIP hosts whose identity the mesh knows. `ship`: pull from every SHIP-advertised host. |
| `messaging.max_inbox_messages` (default changed) | `5000` (was `0`) | restart | Messages one recipient's inbox may hold. `0` = unlimited. |
| `messaging.max_inbox_bytes` (default changed) | `67108864` (was `0`) | restart | Message body bytes one recipient's inbox may hold. `0` = unlimited. |

## Known limits

- **Topic names still go out in public lookups.** Discovery asks the SHIP/SLAP trackers which hosts carry each hosted
  topic; `mesh` filters the answers, not the question. A closed network that must not reveal its topics uses
  `[overlay] named_peers`, which makes no public lookup.
- **Pacing per host.** Each discovered host gets a pacing bucket kept for the life of the sync loop, and slow hosts early
  in a run can use up the run's deadline before later hosts are reached; the next run tries again. This matters most
  with `overlay.gasp_peers = "ship"`.
- **How a unit is classified.** Anvil decides whether an `anvil-*` unit is a node from its effective `ExecStart`
  (the unit file plus drop-ins in `<unit>.service.d/`) and its `User=`. A standard install (`User=anvil`,
  `ExecStart=/opt/anvil/anvil ...`) is always a node. A unit Anvil cannot classify stops `anvil upgrade` and other
  CLI network commands as before (see above). Two layouts can mislead the check: a node started by a program whose
  name and arguments never mention anvil and that doesn't run as `User=anvil` is treated as not a node (the CLI then
  ignores its proxy setting and `anvil upgrade` doesn't restart it), and drop-ins attached through an alias name or
  kept as dot-files (which systemd ignores) are read differently from systemd. Name such a unit's program `anvil`,
  set `User=anvil`, or pass `--config`.
- **The automatic-update check still lists a non-node unit.** On a box with an `anvil-*` unit that is not a node,
  `anvil doctor` marks `automatic-update desired state` ✗ with `unit_unrecognized` for that unit, so `sudo anvil upgrade`
  ends with `Upgrade partial ... some issues need manual follow-up` although the upgrade completed and the unit was not
  stopped or restarted. Automatic updates still run for the node. Renaming the unit so its name doesn't start with
  `anvil-` clears the mark.
