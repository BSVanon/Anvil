# Anvil v3.9.10 release notes

This release fixes four problems found while rolling out v3.9.9. It adds no feature, config key or default change.
Nodes on v3.9.8 should upgrade straight to v3.9.10; read the [v3.9.9 notes](release-notes-v3.9.9.md) first, since
everything in them is included here.

## Read before you upgrade

- Upgrade with `sudo anvil upgrade`, one run per box, as always.
- **A declared topic that says it needs reindexing.** On v3.9.9 (and earlier, on a closed network that syncs declared
  topics from named peers), GASP sync marked a declared topic's index as needing a rebuild every time it pulled into
  that topic, and `anvil doctor` warned `declared topic TOPIC needs reindexing`. The index and its lookups were
  correct; only the mark was wrong. v3.9.10 no longer sets it, but a mark already set stays until a rebuild. If doctor
  shows that warning after you upgrade, clear it once: stop the node (`sudo systemctl stop anvil-NAME`), run
  `sudo anvil topic reindex TOPIC`, and start it again (`sudo systemctl start anvil-NAME`). The rebuild needs the node
  stopped.

## Fixed

- **GASP sync no longer marks declared topics for reindexing.** While walking a pulled transaction's inputs, GASP asks
  the topic what it would admit. That question now runs as a look-only check, as the graph anchor check already did,
  so it no longer touches the topic's index state.
- **`anvil doctor` and automatic updates ignore units that are not nodes.** v3.9.9 taught `anvil upgrade` to skip an
  `anvil-*` systemd unit that clearly isn't a node, but the automatic-update check still listed such a unit as
  `unit_unrecognized`, so doctor failed `automatic-update desired state` and `sudo anvil upgrade` ended with
  `Upgrade partial`. It now skips the unit too. A unit Anvil cannot classify, or one whose file changed on disk since
  systemd loaded it (run `sudo systemctl daemon-reload`), is still reported.
- **A GASP sync run that reaches its time limit says so.** A run cut at `overlay.gasp_sync_run_timeout_secs`
  (600 by default) left no line in the journal. It now logs one warning, `GASP sync run reached its time limit`; the
  next run continues from where each peer left off. A node's first catch-up of its app and declared topics can take a
  few runs.
- **Failures of other overlay hosts are warnings, not errors.** Since v3.9.9 asks the SHIP trackers about every hosted
  topic, unreachable outside hosts produced a steady stream of `Error querying host`, `Error querying tracker` and
  `RequestNode failed` lines at ERROR. They are other hosts' problems, not your node's, and now log at WARN.
