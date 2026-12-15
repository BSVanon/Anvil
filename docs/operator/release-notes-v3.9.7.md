# Anvil v3.9.7 release notes

This release lets the API host serve a site map's pages under `/content`,
counts unlisted nodes anonymously in the public mesh census, and adds opt-in
per-application browser origins for inscribed content. Declared topics gain
three opt-in admission settings. The node wallet sweeps coins that an early
scanner recorded but funding could not use, and a settled wallet repair now
survives a restart. It adds no new primitive family; the
[contract](../V4_CONTRACT.md) still names the families.

## Read before you upgrade

- A node on v3.9.6 may upgrade straight to v3.9.7. A node on an older release
  should read the notes of each release in between: everything in them is
  included here.
- Upgrade with `sudo anvil upgrade`, one run per box, as always.
- **`/content/<map>` on the API host now opens the site.** When the content is
  an `ord-fs/json` site map, `/content/<map>` redirects (302) to
  `/content/<map>/index.html`. Before, it served the map's JSON. Add `?raw` to
  read the JSON; any value of `raw` works. Non-map content is unchanged and
  ignores `raw`.
- **Malformed `/content` locators now answer 400.** A signed, negative,
  non-numeric or overflowing vout or sequence, or a second underscore, answered
  404 or a fetch error before; a txid that is not hex answered 502. All now
  answer 400. Valid requests are unchanged.
- **Unlisted nodes are counted anonymously by default.** An unlisted node, open
  or closed, now sends a daily anonymous tag that listed nodes publish in their
  signed heartbeat, so `/mesh/nodes` counts it in `private_count`. See
  "Private-node census" below for what the tag reveals. To opt out, set
  `mesh.private_census = false` and restart.
- **Node wallet: a coin from an early scanner is swept once.** On a node funded
  before the identity-address sweep existed, a coin that `anvil wallet` counted
  but funding could not select is now swept by the next wallet scan into normal
  change, at the usual sweep fee: one transaction from the node's key to the
  node's key. Until then, doctor's new `wallet.funding` check warns, and
  `/wallet/summary` reports such coins under `unfundable` instead of counting
  them in the `default` balance.
- **Declarations that use the new admission settings need v3.9.7 everywhere.**
  A host older than v3.9.7 refuses to load a declaration that carries
  `single_match`, `admit_on` or `max_tx_beef_bytes`. Upgrade every host that
  loads a declaration before adding them. Adding any of them changes the
  declaration's fingerprint.

## Added

- **ORDFS directory paths on the API host.** `GET /content/{pointer}/{path...}`
  serves the files of an `ord-fs/json` site map, so a site's relative links
  work through any node's API host, not only on a gateway site host. `pointer`
  is any locator the ordinary `/content` route accepts, including `:-1` for the
  latest version.
  - `/content/{pointer}/` serves `index.html`;
  - `/content/{pointer}/path` serves the exact entry, or redirects (301) to
    `path/` when only `path/index.html` exists;
  - a missing path serves the map's `404.html` with 404 when present, otherwise
    a plain 404; a directory path on non-map content is 404; an invalid map
    answers 502 `invalid site map`.

  Matching is exact and case-sensitive on the decoded path, and both redirects
  keep the query string. `/app/{name}` for a map listing now opens
  `/content/{locator}:-1/`, the latest version's directory, or, with
  `content.isolated_host` set, the application's label host
  `https://<label>.<isolated_host>/`. See the
  [API reference](../API_REFERENCE.md).
- **Per-application origins (opt-in).** With `content.isolated_host` set, a
  top-level browser navigation to `/content/...` on the main host redirects to
  `https://<label>.<isolated_host>/...`. Only a GET that carries both
  `Sec-Fetch-Mode: navigate` and `Sec-Fetch-Dest: document` redirects; a
  request without those headers (an older browser, a script, a tool) is served
  on the main host as before. The label is the application's origin
  outpoint (lowercase base32 of the display-order txid, `-`, the vout), so each
  inscribed application gets its own browser storage and wallet permissions,
  kept across versions when the node tracks the origin. Fetches, subresources,
  HEAD and `?raw` reads are served in place, and label hosts serve every route,
  so existing reads keep working. Empty (the default) changes nothing.
  - On a label host, another application's content opened as a page or a
    frame redirects to that application's own label host, so it doesn't run
    with this application's storage or wallet permissions. Other content from
    another origin is still served in place for asset loads, with
    `Content-Security-Policy: sandbox`. When the node can't read a content's
    recorded origin (a storage error), the label host serves that content in
    place with the same sandbox header, never unscoped. Label-host responses
    carry `Origin-Agent-Cluster: ?1`.
  - With `content.isolated_host` set, a CORS preflight for a paid route such
    as `/data` that asks for `x-bsv-auth-*` headers gets the paid-route allow
    and expose header lists even on a node that doesn't charge, so a
    label-host application can make signed calls. With the key empty, the
    preflight is unchanged.
  - An application keeps one origin across its pages only when they are
    reached through its site map (`/content/<map>/<path>`) or are tracked
    versions of its origin. A separately inscribed page outside the site map
    opens on its own label host.
  - Wildcard DNS and a wildcard TLS certificate for `*.<isolated_host>` are the
    operator's to provide, normally on a reverse proxy that passes the `Host`
    header. Use a separate registrable domain, not a subdomain of the node's
    own: see [Settings](settings.md).
  - Doctor's new `content.isolated_host` check fetches one label host and warns
    when DNS, TLS, routing, access control or node identity doesn't match.
- **Private-node census.** `/mesh/nodes` on an open, listed node adds
  `private_count` (distinct daily anonymous tags) and `private_nodes` (up to
  500 `{tag, linked}` entries, where `linked` lists the listed nodes that
  reported a connection to that tag). Each node is counted once: an unlisted
  node anonymously, a listed node (open or closed) by name. The tag reveals that
  a hidden node still exists and which listed nodes it connects to; a stable
  peer set can let an observer follow the same hidden node across daily
  rotations. It never reveals the node's identity, name, address, version,
  height or topics.
- **Declared-topic admission settings (opt-in).** A declaration's `admission`
  may add:
  - `scan: "single_match"`: admit only when exactly one output satisfies a
    rule; more than one refuses the transaction (`topic_multiple_matches`).
    Payment and change outputs that match no rule don't count.
  - `max_tx_beef_bytes` (1,024 to 67,108,864): refuse a matching transaction
    whose stored BEEF, measured exactly as the topic's quota charges it,
    exceeds the value (`topic_tx_beef_too_large`). Equal is admitted.
  - `admit_on: "network_accepted"`: admit only after a broadcaster reports this
    exact txid as accepted (`SEEN_ON_NETWORK`, `MINED`, `IMMUTABLE` or
    `CONFIRMED`), or the transaction carries a valid merkle proof. A public
    submit asks synchronously, within 15 seconds; GASP sync only asks for
    status and never relays. Refusals: `network_rejected`,
    `network_double_spend` (422) and `network_unconfirmed` (503,
    `Retry-After: 5`). If no broadcaster answers during GASP sync, the page
    fails and is retried from the same cursor, so an outage loses no item.

  Without these fields a declaration behaves exactly as before. In a submit
  tagged with several topics, a refusal from any one refuses the whole submit.
  Both submit routes return the same coded body. Doctor warns when a loaded
  declaration uses `network_accepted` and the node has no broadcaster. See
  [Declaring a topic](../DECLARING_A_TOPIC.md).

## Security

- **Built with Go 1.27.5 and golang.org/x/net 0.64.0.** They fix upstream
  issues in Go's HTTP, HTTP/2, multipart form, JSON, content-type and
  domain-name handling (GO-2026-7037, GO-2026-7038, GO-2026-7039,
  GO-2026-7049, GO-2026-7051, GO-2026-7052). Most are excessive CPU or memory
  use that a node's public routes could reach. Building from source now needs
  Go 1.27.5; an older Go 1.21 or later downloads it automatically.
- **Release binaries no longer embed the build machine's source paths.**

## Fixed

- **Coins an early scanner recorded are swept into usable change** (above).
  The doctor check `wallet.funding` reports their count and sats.
- **A settled wallet repair survives a restart.** The reconciler writes a
  settled marker (file mode 0600, written atomically) and restores it at boot
  only when the wallet still matches, so a restarted node no longer re-walks
  its history for hours with advertisement mints paused. Any wallet write that
  could need a re-walk clears the marker. A wallet write still in progress
  when the reconciler checks, or a check cut short at shutdown, doesn't clear
  it. The restore at boot takes at most 10 seconds; past that, the node starts
  and re-checks instead of delaying start-up.
- **A lookup answer or GASP node always carries its own transaction.** A
  stored BEEF that also held an unrelated transaction could be read back with
  the other transaction's graph, so a lookup, a GASP node or a later spend
  could get a BEEF without the output's own transaction. Storage now reads
  each stored BEEF with its own transaction as the subject and writes that
  transaction last (BRC-62 ordering). BEEFs already stored are read
  correctly without a migration, and stored-byte counts don't change.
- **The heartbeat api_url self-check retries.** A failed first check is retried
  after 15 s, 30 s, 1 min and 2 min, then every 5 min until it passes.
- **A paused advertisement mint no longer logs ERROR every interval.** The
  overlay engine's refused advertisement create, while the mint gate is
  paused, is logged at debug. Doctor's `federation.advert_url` still shows the
  pause.
- **Declared-topic stored-bytes quota stays exact.** Deleting a topic's last
  output of a transaction removes its BEEF and auxiliary records; proof
  updates recharge the counter; an auxiliary rewrite can no longer bring back a
  deleted output. The legacy `/overlay/submit` refuses a full topic with the
  same coded 507 `topic_storage_full` as `/submit`, and every refusal is
  counted. GASP skips a topic at quota before downloading graphs and resumes
  when it has room.
- **Concurrent requests for one site map share one bounded fetch**, which a
  cancelled caller cannot cancel for the others.

## Config keys added

The keys are in [Settings](settings.md).

| Key | Default | Applies | Meaning |
|---|---|---|---|
| `mesh.private_census` | `true` | restart | An unlisted node contributes a daily anonymous tag to the public mesh census. `false` opts out. |
| `content.isolated_host` | empty | restart | Parent DNS host for per-application content origins. Empty keeps the feature off. |

## Requirements

The README's requirements now follow measurements: **1 GB RAM minimum, 2 GB
recommended for a busy node; 1 GB disk minimum, 3 GB or more for a busy node**,
plus each declared topic's quota. Peak resident memory (VmHWM) measured:

- live nodes on v3.9.6, after 5–6 hours up: 108–233 MB; data directories
  154–475 MB, and 2.6 GB on the busiest node;
- five v3.9.7 nodes through a 62-minute envelope flood: 237–263 MB; data
  directories about 0.4 GB each;
- a v3.9.7 node whose wallet holds a long repair history (about 12,000 failed
  and 120,000 other records): 347–388 MB, with a 312 MB data directory.

The binary is about 52 MB.

## Known limits

- **Built-in TLS can't serve per-application origins yet.** Gateway mode's
  built-in TLS doesn't obtain the wildcard certificate for
  `*.<isolated_host>`; use a reverse proxy for it.
- **A size refusal can leave an input marked spent.** For `max_tx_beef_bytes`,
  the overlay engine marks an already-stored input spent before the final size
  check. A refusal stores and charges no output from the refused transaction,
  but doesn't undo that mark. Submits through Anvil's routes check before any
  output is stored for any topic; internal engine paths without that context
  check per topic, so an earlier topic can already have stored its outputs.
- **GASP doesn't sync an unmined transaction that spends an output the node
  already holds.** As in the reference overlay engine, such an item reaches the
  node by submit propagation, or by GASP once its parent is mined.
- **A failed legacy-coin sweep that also reserved another input** releases
  only the legacy coin; the other input stays reserved by the failed action.
