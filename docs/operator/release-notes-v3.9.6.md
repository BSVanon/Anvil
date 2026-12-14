# Anvil v3.9.6 release notes

This release lets a gateway site be a multi-page site described by one
ORDFS-compatible path map. It also lets operators bound and inspect a site's
content scope. A node no longer mints advertisements for a public url that other
overlays refuse, and doctor warns before a declared topic fills its quota. It
adds no new primitive family: site maps are part of content serving, and the
[contract](../V4_CONTRACT.md) still names the families.

## Read before you upgrade

- A node on v3.9.5 may upgrade straight to v3.9.6. A node on an older release
  should read the notes of each release in between: everything in them is
  included here.
- Upgrade with `sudo anvil upgrade`, one run per box, as always.
- **Advertising needs an advertisable public url.** If `node.public_url` is
  set but fails the overlay's own rule (`https://`, not `localhost`, no path),
  the node no longer mints SHIP or SLAP advertisements for it. It logs one
  warning at startup with the fix, and doctor's new `federation.advert_url`
  check warns. Before, such a node kept minting advertisements that other
  overlays refused. While the url is not advertisable, the node also skips its
  advertisement sync, so it does not revoke advertisements it made earlier
  under another url. Set `node.public_url` to the node's HTTPS API host and
  restart to advertise.
- **Doctor warns earlier for declared topics.** `overlay.declared_quota` now
  warns at 80% of a topic's stored-bytes quota by default, not only when the
  topic is full. A node with a topic between 80% and 99% shows a new warning
  after the upgrade. Change the threshold with `overlay.topic_quota_warn_percent`.
- **A site whose latest version is `ord-fs/json` changes behaviour.** Before,
  `/` on that site host served the JSON itself. Now the JSON is read as a path
  map (below), and `/` serves its `index.html` entry, or 404 if it has none.
  Sites whose latest version has any other content type are unchanged.

## Added

- **Site maps (ORDFS-compatible).** When a site's latest version (or its pin)
  has content type `ord-fs/json`, the site host serves real paths from it:
  - `/` serves `index.html`;
  - `/path` serves the exact entry, or redirects (301) to `/path/` when only
    `path/index.html` exists;
  - `/path/` serves `path/index.html`;
  - a missing path serves the map's `404.html` with status 404 when present,
    otherwise a plain 404;
  - an invalid map answers 502 `invalid site map` on every path.

  A map is a flat JSON object of relative paths to `ord://TXID_VOUT` or
  `TXID_VOUT`, at most 16,384 entries and 4 MiB. Every map response carries
  `X-Site-Map` with the map's outpoint; served entries carry their own
  `X-Outpoint`, content type and ETag. Map entries join the site's content
  scope. See [Gateway: Site maps](gateway.md#site-maps-ordfs-compatible) for
  the full rules.
- **Cross-origin reads on site hosts.** On every site host, map or not, root,
  map-path and `/content/` responses (errors included) send
  `Access-Control-Allow-Origin: *` and expose `X-Origin` and `X-Outpoint`
  (and `X-Site-Map` on map responses).
- **`/app/{name}` opens a site map's home page.** When a public catalog
  listing's content origin is a valid site map with an `index.html` entry,
  `/app/{name}` and the explorer route redirect to that entry. Anything else
  (not a map, an invalid or unreachable map, no `index.html`, or
  `[content] serve = "off"`) keeps the usual redirect to the content origin.
- **Site scope limits and overrides.** The scope walk bounds are now config
  keys: `gateway.scope_max_depth`, `gateway.scope_max_outpoints` and
  `gateway.scope_max_bytes`. Their defaults equal the old fixed limits (4,
  2000, 32 MiB). The walk itself now also follows versioned references and
  site-map entries (below), so a scope can be larger than before and reach a
  limit sooner. One site can override any or all of them, effective
  immediately, with `PUT /admin/sites/{entry}/scope-limits` or
  `anvil gateway site limits`; `DELETE` restores the node-wide values.
- **Truncated scopes are reported.** A scope walk that stops at a limit stays
  usable, is logged once, is counted in gateway statistics, and is listed by
  the new `gateway.scope_truncated` doctor check with the origin and limit.
- **Versioned references are followed.** `/content/<outpoint>?seq=N`,
  `:N` and `:-1` references in site content resolve to the named version and
  are walked, so their targets join the scope.
- **Site scope report.** `GET /admin/sites/{entry}/scope` and
  `anvil gateway site scope` show a site's origin, effective latest version,
  version history, scope state, truncation, bytes fetched, effective limits and
  their source, and whether the latest version is a valid site map. Outpoints
  are sorted and paged. It is operator-only.
- **Self-checked API url in the heartbeat.** A node's signed heartbeat may
  carry `api_url`: its `node.public_url`, included only when the url is HTTPS
  with a host, the node is open (no allowed peers) and listed, and the node's
  own `GET <url>/status` returned its identity key. The node makes that
  request to itself at startup and every 30 minutes; a node that cannot reach
  its own public url (for example behind NAT without hairpin) logs that the
  check failed and leaves the field out. `GET /mesh/nodes` prefers a peer's
  `api_url` for its `url`, marks it with `evidence.heartbeat_url: true`, and
  ignores internal hosts such as IP literals, `localhost` and `.local` names.
  The receiving node does not re-check the url; the signature proves only
  which identity published it. See
  [Mesh nodes](../API_REFERENCE.md#mesh-nodes-response-shape).
- **Early warning before a declared topic fills.** The new key
  `overlay.topic_quota_warn_percent` (default 80) sets when doctor's
  `overlay.declared_quota` check warns. The check now carries `used_percent`,
  the node logs a warning each time a topic crosses up through the threshold,
  and
  `GET /admin/topics` adds `used_percent` to each storage entry.
- **A coded refusal when a declared topic is full.** A submission to a declared
  topic at its `overlay.topic_max_bytes` quota now answers 507 with code
  `topic_storage_full`, on both `POST /submit` and `POST /overlay/submit`.
  Before, `/submit` answered 400 `submit failed` and `/overlay/submit`
  answered 500 `submit failed`.

## Fixed

- **Advertisement backoff.** A wallet `completed` verdict no longer clears the
  advertisement failure backoff. It clears only once the advertisement is
  found stored (or, for `publish_topics`, its delivery completes), so a node
  whose advertisements are refused backs off instead of retrying every cycle.
  The wait starts at the advertise interval and doubles per failed cycle, up
  to 24 hours.
- **Doctor shows the advertisement state.** `federation.advert_url` reports the
  public url, whether it is advertisable, why minting is paused, the failure
  streak, and the next allowed try. It warns at a streak of three or more.
  `anvil doctor` prints it in a new Federation Adverts section.

## Config keys added

The keys are in [Settings](settings.md).

| Key | Default | Applies | Meaning |
|---|---|---|---|
| `overlay.topic_quota_warn_percent` | `80` | restart | Stored-bytes percentage at which a declared topic is reported near its quota (50–99). |
| `gateway.scope_max_depth` | `4` | restart | Site-scope walk depth (1–16). |
| `gateway.scope_max_outpoints` | `2000` | restart | Most outpoints in one site scope (100–200,000). |
| `gateway.scope_max_bytes` | `33554432` (32 MiB) | restart | Most bytes one site-scope walk fetches (1 MiB–1 GiB). |

Per-site scope-limit overrides apply immediately and are stored in their own
file in the data directory, apart from the sites files.

## Known limits

- **Page-to-page links outside a site host.** Site-map paths are served only
  on a gateway site host. Through `/app/{name}` or `/content/<map>` on the API
  host, the home page opens, but its links to other pages, relative or
  absolute, do not reach the map. An ORDFS-style directory route on
  `/content` is planned.
- **`/app/{name}` reads the content origin.** To tell whether a listing is a
  site map, `/app/{name}` fetches its content origin, waiting at most 5
  seconds before it falls back to the usual redirect. A verdict is cached per
  outpoint; a failed fetch is not, so it is tried again on the next request.
- **Missing paths differ from some ORDFS servers.** Anvil answers a missing map
  path with 404 (or the map's `404.html`). Some ORDFS servers serve the root
  `index.html` with a 200 instead.
- **A coin recorded by an early release's scanner may not fund
  advertisements.** On a node funded before the identity-address sweep
  existed, such a coin can be counted as spendable by `anvil wallet` but not
  selected to fund advertisement mints or sends, so minting fails with
  `not enough funds` before any spend. No sats are lost, and the node keeps
  serving; it is just not advertised. Sending a small fresh coin to the node's
  identity address works as usual: the scanner sweeps it and minting can fund
  from it. A fix that sweeps the old coin is planned.
- **Advertisement errors are still logged.** While the mint gate is paused,
  the overlay engine logs a refused advertisement create at ERROR each
  advertise interval.
