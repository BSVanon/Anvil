# Anvil v3.9.4 release notes

This release helps the v3.9.3 wallet repair settle and makes GASP sync lighter
on the overlays it pulls from. It also quiets the wallet's send retry and makes
two more data files owner-only. It adds no new primitive family. The
[contract](../V4_CONTRACT.md) still names the families.

## Read before you upgrade

- A node on v3.9.3 may upgrade straight to v3.9.4. A node on an older release
  should read the notes of each release in between: everything in them is
  included here.
- Upgrade with `sudo anvil upgrade`, one run per box, as always.
- **GASP sync now paces itself.** By default a node sends at most 5 GASP
  requests a second to any one remote host. A node catching up on a large
  backlog takes longer, but sends far fewer requests. See "Config keys added".

## Changed

- **The wallet repair waits out a short WhatsOnChain cool-down.** When
  WhatsOnChain answered 429, the repair's status check recorded a fault, and a
  transaction with a fault never settles. On a busy node this kept the repair
  from settling, and advert minting stayed paused. The check now waits for a
  cool-down that ends within one minute, at most two minutes in all per check,
  with each request still bounded at 30 seconds. A longer cool-down, the daily
  cap or any other failure is still a fault, as before. Only the repair waits.
  The wallet library's own status and proof lookups keep their old behaviour.
- **An unconfirmed spend answer is checked against a proof.** Some providers
  report that an input was spent, but never whether the spending transaction is
  mined. The repair used to treat such an answer as not yet deep and wait for a
  provider that reports confirmation. It now asks for the spending transaction's
  proof, checked against the node's own headers, as it already did for a
  confirmed answer. A proof at or beyond `wallet.reconcile_conflict_depth` is a
  conflict. A shallower proof waits with its depth. With no proof (the spender
  is not mined) it waits as before, and records no fault. The cost is at most
  one more lookup per such answer, from the cycle's budget.
- **The wallet's send retry is quieter.** When the node retries transactions
  waiting to send after a parent failed, the wallet library's per-batch lines
  are logged at debug level. The retry's one warning replaces txids with
  `<txid>` and counts the lines it quieted as `quieted_lines`. When the
  library refuses some transactions without an error (a double spend, a
  service error, an invalid transaction), the retry logs one warning with a
  count for each kind and no txids.
- **GASP sync checks a SHIP or SLAP root before fetching its ancestors.** It
  asks the topic's own admission rule about the root transaction alone, which
  is exact for SHIP and SLAP (they decide each output from that output alone).
  A root the rule refuses is skipped without fetching its unmined ancestors. It
  is counted as `root_precheck_refused` on the sync run's log line, and the
  sync moves on as before. Other topics walk the full graph as before.
- **GASP sync asks a peer once for an input it refused.** Within one pull from
  a peer for one topic, an input the peer answered with a 4xx (after the
  existing retry of a 404 under the parent) is not asked for again.
- **Data directory privacy.** The declared-topic migration marker and the
  wallet library's version file are now written owner-only (`0600`). The v3.9.3
  exception for them is gone. A copy already on disk keeps `0640` until it is
  next rewritten, still inside the owner-only data directory.

## Config keys added

The key is in [Settings](settings.md). It takes effect on restart.

| Key | Default | Meaning |
|---|---|---|
| `overlay.gasp_peer_requests_per_sec` | `5` | Most GASP requests a second to one remote host, shared by every topic and sync run. The first page and every node request count. `0` turns the limit off. Range 0 to 10000. |

## Known limits

- **GASP pre-check.** Only SHIP and SLAP offer it. The admission library still
  logs one "no outputs admitted" line for each root it refuses. Before, it
  logged one for each transaction submitted, ancestors included.
- **GASP graph limits.** The v3.9.3 limits are unchanged: bytes are counted for
  each output requested, and a single dependency over about 16 MiB is always
  refused. The request pacing above now also bounds what one run fetches from
  one host.
- **Unconfirmed spends with no proof.** A spender that never gets mined leaves
  the transaction waiting. The repair asks for its proof again each cycle.
- **Logging of the node's own sends.** The retry of waiting sends no longer
  names txids (see "Changed"). A first send of the node's own transaction, such
  as an advert, can still log its txid from the wallet library's background
  broadcaster: at info level, or at error level when the send fails. These are
  the node's own transactions, already public.
