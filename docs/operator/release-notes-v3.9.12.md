# Anvil v3.9.12 release notes

This release fixes three problems found after v3.9.11 rolled out. It adds no feature, config key or default change.
Nodes on v3.9.11 upgrade straight to v3.9.12. Nodes on an older release should first read the
[v3.9.11 notes](release-notes-v3.9.11.md), since everything in them is included here.

## Read before you upgrade

- Upgrade with `sudo anvil upgrade`, one run per box, as always.
- Nothing to change in your config.

## Fixed

- **Mesh GASP no longer depends on the public SHIP trackers.**
  - In the default `overlay.gasp_peers = "mesh"`, a node found the peers to sync each app topic with by asking the
    public SLAP trackers for SHIP hosts and querying every host they listed. It then kept only the nodes the mesh
    knows.
  - When those trackers or listed hosts failed, discovery failed with `GASP peer discovery failed`, and the node
    skipped its GASP catch-up for that topic, even with its own mesh peers.
  - Mesh mode now reads the node's own copy of the SHIP records, which every node hosts, and keeps the same peers as
    before. Finding them makes no outside request, so it no longer sends lookups to dead or unrelated overlay hosts.
  - `overlay.gasp_peers = "ship"` works as before.
  - The `tm_ship` and `tm_slap` sync with the tracker list, submit-time propagation and named-peer mode are unchanged.
- **Lookup answers from TypeScript overlay hosts are no longer refused.**
  - Before decoding another host's JSON lookup answer, a node estimates the memory decoding could take, and refuses
    answers over 2 MiB.
  - The canonical TypeScript overlay stack sends each output's BEEF as an array of numbers, one per byte. The
    estimate priced each number as if it could be any JSON value, at many times its real cost. So an ordinary answer
    of a few outputs (about 120 KB) was refused, for example from public SLAP trackers.
  - BEEF in that position is now priced at its measured decode cost, and those answers are accepted. Everything else
    keeps the cautious price, and the 2 MiB limit is unchanged.
  - Number literals now count toward the estimate too: a malformed very long number could make decoding keep more
    memory than the estimate allowed.
- **`anvil doctor` right after a reboot.**
  - The automatic-update observation is kept in `/run`, which is cleared at every boot, and is written again by the
    next hourly `anvil_upgrade.timer` run.
  - Until then, doctor reported two issues, `automatic-update observation` and `automatic-update generation`, even
    though nothing was wrong. It now shows one notice instead:
    `no root observation since boot; the next anvil_upgrade.timer run writes it, or run 'sudo systemctl start anvil_upgrade.service'`.
  - A missing observation still counts as an issue when the timer has already run since boot, when the timer is not
    active, or when its state can't be read.
- **`anvil doctor` on a gateway that doesn't sell storage.**
  - Doctor counted storage's price as "payments configured" even when storage wasn't active on the node. It then
    failed `x402.discovery`, because `/.well-known/x402` correctly lists no priced route.
  - It now counts only prices on routes the node serves. A priced route that is served but missing from discovery
    still fails.
- **No config warning for a `tx_folder` the node will create.** A `content.tx_folder` inside the data dir is created
  on the first write, so the "does not exist yet" warning no longer shows for it. A missing folder outside the data
  dir still warns, since the node can't create it there.
- **Installer welcome text.** When the install is already known to be a gateway, the welcome screen no longer asks for
  1,000,000 satoshis and a wallet. A gateway never spends from its wallet.

## Known limits

- A mesh node syncs an app topic with another mesh node only once that node's SHIP advert for the topic is in its
  local SHIP records. These arrive through the `tm_ship` sync and through propagation when the advert is minted, as
  before.
- A node still refuses a JSON lookup answer whose decode it estimates at over 2 MiB. With the new pricing, a very
  large answer (more than about 700 outputs with non-zero output indexes), or one from a serializer that escapes
  every `/` in its BEEF, can cross that budget and be refused. Ordinary SHIP and SLAP answers fit with room. The
  binary answer format is not affected.
