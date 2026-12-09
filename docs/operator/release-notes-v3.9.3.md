# Anvil v3.9.3 release notes

This release repairs node wallets that hold transactions which never reached the
chain, stops the scanner from importing spent coins again, and makes the node's
data private to the node user. It also fixes GASP sync of shared parents. It
adds no new primitive family. The [contract](../V4_CONTRACT.md) still names the
families.

## Read before you upgrade

- A node on v3.9.2 may upgrade straight to v3.9.3. A node on v3.9.0 should read
  the v3.9.1 and v3.9.2 notes too: everything in them is included here.
- Upgrade with `sudo anvil upgrade`, one run per box, as always.
- **The node wallet is checked against the chain.** Some older nodes recorded
  transactions as pending that never reached the chain, so the wallet showed
  funds that do not exist. After the upgrade the node examines every pending
  wallet transaction:
  - A transaction that was mined gets its merkle proof stored, checked against
    this node's own headers.
  - A transaction is marked failed only on proof that it can never be mined: one
    of its inputs is spent on chain by a different transaction at least 6
    blocks deep, or it spends an output of a transaction already proven dead.
    Its listed outputs are then released from the wallet's funding.
  - **Inputs are never restored.** A failed transaction keeps its inputs
    claimed.
  - Any lookup fault, disagreement or shallow conflict leaves the transaction
    unchanged for a later cycle.
- **On a damaged wallet the first pass takes hours, and a day or more on a
  badly damaged one.** It makes paced calls to
  the public chain services the node is configured with (its ARC broadcaster,
  block explorers and proof providers), and those calls carry the txids and
  outpoints of the wallet's pending transactions. It runs by itself and the node
  serves normally meanwhile.
- **Advert minting pauses until the repair settles.** The node does not mint
  its own SHIP and SLAP adverts while the repair is running, while its last mint
  is still pending in the wallet, or while it backs off after failed mints
  (the wait doubles, up to 24 hours, and survives a restart). Adverts the node
  already has are not affected. Revokes follow the rules from v3.9.2.
- **Watch the repair with `anvil wallet` or `anvil doctor`.** While it runs, the
  wallet's balance is labelled "not yet checked against the chain". Treat that
  balance as unproven until the repair line reads "settled".
- **Node data is private to the node user.** See "Data directory privacy" below.
  Some CLI commands now need `sudo`.
- **`anvil wallet` prints different output.** See "Wallet output" below. Scripts
  that read `anvil wallet -json` must change.

## New

### Wallet repair

- The reconciler runs by default on a node with a wallet. It starts after the
  wallet's first scan, then runs every `wallet.reconcile_interval_secs`, on each
  new block, and back to back while a pass is unfinished. A pass that fails
  waits 30 seconds first, and the wait grows to 30 minutes.
- The wallet counts as settled when a pass from the first pending transaction
  ends having failed nothing, with every examined transaction settled. An outage
  never settles it. A transaction that stays unresolved over repeated passes
  spanning at least six hours is counted as stuck and stops holding the wallet.
  Doctor reports it.
- A funding-address sweep whose coin is still unspent and that no source has
  seen is posted to the network again, at most once a day per coin. This needs
  the ARC broadcaster: with `[arc] enabled = false` nothing is re-posted.
- Once a transaction is proven dead, its outputs are released from funding. A
  bounded, resumable backfill does the same for transactions failed earlier. It
  never releases the outputs of one that is mined, seen on the network or spent
  by the wallet itself, and it skips an output an action has reserved.
- The details are in [Settings](settings.md#v393-wallet-reconciler-keys).

### Wallet reorganisations

- When this node's headers drop a block, the wallet clears the proofs in that
  block and examines its completed transactions again by the same rules: one
  mined again gets its new proof, and one whose input is now spent by a deep
  enough conflict on the new chain is failed. The wallet reads unsettled until
  that pass ends.
- A reorganisation that happened while the node was down is caught after a
  restart. The node checks stored proofs from a saved checkpoint, over a window
  of the larger of 144 blocks and `wallet.reconcile_conflict_depth`. The first
  run after this upgrade checks every stored proof.
- Before any write that rests on a conflict, the node checks that the conflict's
  block is still on its chain. If it is not, nothing is written that cycle and
  the transaction waits for a later cycle. That is not an error.

### Wallet summary

- `GET /wallet/summary` is a new operator route. It returns counts and sums
  only: balances per basket, transaction counts per wallet status, and the
  repair state with `repair_active`. It names no txid, amount of a single
  transaction or address.
- `anvil doctor` has a wallet section built on it. While the repair runs it is
  information, not an issue. After several passes without finishing, doctor
  warns. Stuck transactions, a failed last cycle or a disabled reconciler are
  also warnings. Coins stranded behind dead transactions, and failed
  transactions that are in fact mined or seen, are listed as report-only lines.
  A wallet issue in doctor never rolls back or retries an upgrade. The upgrade
  reports "partial" and nothing more.

### Wallet output

- `anvil wallet` no longer prints "Outputs: N spendable of M listed". It prints
  transaction counts by status and a "Wallet repair:" line.
- `anvil wallet -json` drops `spendable_outputs`, `listed_outputs` and
  `total_outputs`, and adds `balances`, `transactions`, `repair_active` and
  `reconcile`.
- `anvil wallet outputs` prints counts. The full listing needs `--list`, with
  `--limit` and `--offset`.
- Balances are exact above 4,294,967,295 sats; the old clamp is gone. A basket
  too large to sum in one read is marked partial, and the balance is then "at
  least" the number shown.

### Data directory privacy

- The daemon now runs with umask `0077`, and at start it clears group and other
  access on its data directory and on the child directories it owns. Files it
  creates are owner-only, including any it writes outside the data directory,
  except two small marker files inside it (the declared-topic migration marker
  and the wallet library's version file), which keep group read behind the
  owner-only directories.
  Another account that must read such a file needs root or membership of the
  `anvil` group.
- `anvil deploy` creates data directories with mode `0700`.
- `sudo anvil upgrade` runs `anvil doctor --yes` after the swap, which fixes an
  existing box. Doctor reports a data directory that group or other accounts can
  reach, and a node config that holds a secret (`identity.wif` or
  `api.auth_token`) and is readable by other accounts. With `--yes` it fixes
  both: the directories lose their group and other bits, and that config file
  becomes mode `0640`, owner `root`, group `anvil`.
- Commands that read node data directly now need `sudo`: `anvil config show`,
  `anvil config get`, `anvil topic list`, `anvil topic check` and
  `anvil upgrade auto status`. Run without it, they say so.

## Config keys added

All keys are in [Settings](settings.md). Each needs a node wallet, takes effect
on restart, and treats `0` as the default.

| Key | Default | Meaning |
|---|---|---|
| `wallet.reconcile` | `true` | Run the wallet reconciler. Off, pending transactions are neither proven nor failed by it. |
| `wallet.reconcile_min_age_secs` | `3600` | How old a pending transaction must be before it is examined. Range 1 to 2592000. |
| `wallet.reconcile_conflict_depth` | `6` | Confirmations a conflicting spend needs before a transaction counts as dead. Range 6 to 1000. |
| `wallet.reconcile_batch` | `100` | Pending transactions read per cycle. Range 1 to 1000. |
| `wallet.reconcile_lookups` | `50` | Upstream calls per cycle, at least one second apart. Range 5 to 1000. |
| `wallet.reconcile_verdicts` | `200` | Status changes and re-posts per cycle. Range 1 to 10000. |
| `wallet.reconcile_workers` | `4` | Status changes applied in parallel. Range 1 to 32. |
| `wallet.reconcile_interval_secs` | `300` | Seconds between cycles; a new block also starts one. Range 60 to 86400. |

The defaults suit most nodes. Raising `wallet.reconcile_lookups` shortens the
first pass on a large damaged wallet, but sends more calls to public services.

## Changed

- The wallet scanner no longer imports a coin the wallet has already spent
  (see Fixed).
- Wallet transaction status and merkle path answers are checked against this
  node's headers and fail closed. A proof counts only when its root matches the
  local header at its height. "Not found" needs a positive not-found from every
  source, and any fault or ambiguity is an error. An ARC `REJECTED` or `UNKNOWN`
  answer is not taken as proof of anything. A transaction with a height lock
  above the chain tip is no longer counted as final.
- The new wallet code logs counts only: no txid, amount or address. Errors from
  the wallet's status and proof paths name no txid.
- GASP sync bounds the dependency graph it pulls for one item with
  `overlay.gasp_max_graph_nodes` and `overlay.gasp_max_graph_bytes` (already in
  [Settings](settings.md)).

## Fixed

- **The scanner re-imported spent coins.** While an address provider still
  listed a coin the wallet had spent, the scanner could bring it back. On
  v3.9.1 and v3.9.2 a coin spent by a completed sweep could be swept again
  (this healed later), and a withdrawn earning could be inserted again as
  spendable (this did not heal). On v3.9.0 any still-listed coin already swept
  could be swept again. Before inserting a listed coin, the scanner now checks
  the wallet's own records: the output rows at that outpoint and its sweeps. It
  reads at most 8 rows of each kind and never contacts the network. If the check
  fails, it skips the coin and tries again on the next scan. It never resets a
  row.
- **GASP sync refused shared parents again and again.** A sync now completes
  only the page root and admits its dependency graph in ancestor order, within a
  per-item budget. A parent shared by several items no longer comes back
  refused on each run.
- The wallet's balance and counts no longer fail on a wallet with more than
  32766 distinct transactions in one basket.

## Known limits

- **First pass.** On a large damaged wallet the first pass takes hours, and a
  day or more on a wallet with tens of thousands of pending transactions. Its
  time depends on how fast the public services answer. Advert minting waits for
  it.
- **Some coins stay listed.** A coin from a re-signed copy of a transaction, and
  change from a transaction the wallet library failed on its own that cannot be
  proven dead, stay listed. `anvil doctor` reports the second kind as stranded.
  A coin can briefly be reserved by an action while the repair releases it; the
  next backfill pass settles that.
- **Stranded count.** If the node stops, or its wallet store fails a write, in
  the moment after a transaction is failed, a coin that transaction keeps
  claimed can be missed by the stranded count (or counted twice). The coin
  stays on chain under the node's key.
- **Reorganisations.** After a reorganisation, the outputs of a transaction
  under re-examination stay fundable until the pass ends. If a reorganisation at
  least 6 deep moves a conflict into another block, the transactions that rest
  on it wait and the wallet stays unsettled, so adverts stay paused. This errs
  on the safe side. A chain of missed reorganisations reaching below the catch-up
  window is not detected. A reorganisation naming more than 144 dropped blocks is
  refused and counted, and the wallet stays unsettled.
- **Scanner.** It does not cover a listed coin spent by an application's own
  transaction that is not a sweep. A coin spent by an outside transaction whose
  sweeps all failed is swept again, and the repair then fails that sweep. A coin
  whose incoming transaction the wallet library itself marked failed is no
  longer recovered by a rescan.
- **GASP graph limits.** Bytes are counted for each output requested, so a
  transaction that spends many outputs of one large parent can be refused below
  the size its BEEF suggests. A single dependency over about 16 MiB is always
  refused. Raise the limits if your topics carry such graphs. A graph near the
  limit costs noticeable CPU and memory. No cap exists yet on the total bytes
  fetched from one peer in a run; the run timeout and backoff bound it. A root
  that keeps failing is walked again on the next page. A failure partway through
  a graph can leave part of it stored.
- **Logging of the node's own sends.** When the node re-sends one of its own
  pending wallet transactions, the older send code still logs that txid at
  info or warn level. These are the node's own advert transactions, already
  public.
