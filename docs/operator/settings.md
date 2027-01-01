# Settings

Anvil has one settings mechanism for installation, local administration, and
the authenticated administration API. Every setting name comes from the TOML
tags on the node configuration, so a misspelled or removed key is rejected.

## nginx logging

In every nginx `server` block that fronts a node or gateway hostname, disable
access logging and set the error log to `crit`. Use your configured error log path.

```nginx
access_log off;
error_log /var/log/nginx/error.log crit;
```

At nginx's default `error` level, error entries can include the request line and
its path. Keep `$request`, `$request_uri`, `$uri`, `$args`, and `$query_string`
out of every `log_format`.

Run `sudo bash scripts/nginx_log_check.sh` from the checkout once per box before
and after an upgrade. The check reports pass or fail for each server block.

A gateway that terminates TLS itself has no nginx in front. The gateway's own
logging protections apply to those requests.

## Layers and precedence

The root-owned node TOML is the base. The optional `settings.toml` in that
node's `node.data_dir` is the overlay. An overlay value wins over the base;
arrays replace base arrays rather than being appended.

The overlay is written atomically with mode `0640`; its `settings.lock` is
mode `0660`. Root writers give both files the data directory's owner and group.
Overlay writes take only that data-directory lock. Base edits take the base
file lock first and, when the data directory exists, the data-directory lock
second. Before either file is changed, the complete merged result must pass
configuration validation.

An invalid overlay does not cause a restart loop. Startup ignores it, uses the
base, and records a warning naming the invalid key. `anvil doctor` displays the
same warning.

One part of an invalid overlay is still read: its `[net]` section. Dropping it
with the rest could send direct the traffic you routed through the proxy, so it
is read on its own and never loosens the base's `[net]`. The modes rank `off`,
`onion`, `all`. The overlay's `[net]` applies only if it is at least as strict
as the base's; at the same strictness its values win, and at a lower strictness
the base's `[net]` is kept whole and the warning says so. An unknown key inside
the overlay's `[net]` is skipped on its own. At the same strictness the overlay's
proxy replaces the base's and the warning says the proxy changed, without printing
a URL. A bare `proxy` with the base off asks for nothing, since a proxy is never
used under mode `off`: the base is kept, which is direct. If the overlay asks for
mode `onion` or `all`, but what it asks for cannot be used (a mode other than `off`, `onion` or `all`,
`all` without a proxy, or a proxy that is not `socks5h://host:port`) and the
base is not already as strict, the node starts in that mode with no usable
proxy: every connection that needs the proxy is refused and none goes direct.
`anvil doctor` shows it as a `net.proxy_mode` warning. An overlay that is not
valid TOML has no readable `[net]`: the node starts on the base with the usual
warning, so keep `net.*` in the base file if a damaged overlay must never
change the route. See `docs/operator/proxy-and-tor.md`.

## CLI

The commands accept `-config PATH`; otherwise they use the normal node config.
Output is JSON so the same values can be compared with the administration API.

Node data is readable only by the node user: the data directory is mode
`0700`, its folders have no access for other accounts, and a config file that
sets a secret is `0640`, owner root, group `anvil`. Run these commands with
`sudo`. Without it, `config show|get`, `topic list|check` and
`upgrade auto status` stop with "permission denied" and one line naming
`sudo`. A command that only loads the config does not stop: it warns that the
settings overlay in the data directory could not be read, and uses the base
config alone, so the operator overrides are missing from what it shows or does.
`sudo anvil doctor --yes` makes an older node's directories and config file
private; the node also tightens its own directories when it starts.

```text
sudo anvil config show
sudo anvil config get content.serve
sudo anvil config set content.serve=scoped
sudo anvil config set 'peers.seeds=["wss://peer.example.invalid"]'
sudo anvil config unset content.serve
```

`show` includes the effective value, its source (`default`, `base`, or
`overlay`), whether the key is root-only, and when it applies. Secret values,
including WIFs, tokens, TLS private keys, and provider API keys, are emitted as
`"<set>"`. Secret-like names are redacted at any depth, including fields in
custom maps and arrays of tables.

Changes normally apply after restart. `api.operator_keys` and
`node.settings_restart_hour` report `"now"`; the daemon applies them live. The settings layer does
not otherwise reload running services.

For `content.isolated_host`, DNS and TLS are external prerequisites. Configure
a wildcard DNS record and a wildcard certificate for
`*.<isolated_host>`, normally on a reverse proxy that passes the original
`Host` header to Anvil. Anvil's built-in gateway-mode TLS cannot serve these
label hosts yet; it does not obtain their wildcard certificate. `anvil doctor`
checks one label host and warns when wildcard DNS, TLS, routing, or node
identity does not match.

Prefer a separate registrable domain for `content.isolated_host`, as
`githubusercontent.com` is separate from `github.com`. Label hosts below the
node's own registrable domain are separate origins but the same site: SameSite
cookies ride along, process (Spectre) isolation is weaker, and a `Domain=`
cookie from one app is readable by every app below that parent. Apps should use
localStorage or IndexedDB, never cookies. The node API neither reads nor sets
cookies. Storage and BRC-100 wallet grants carry across versions only when this
node tracks the origin; otherwise each requested outpoint receives its own
label. Wallet prompts show that label, whose 52-character txid part is the 32
display-order txid bytes in lowercase unpadded RFC 4648 base32, followed by `-`
and the decimal vout. Compare it with the app's published origin outpoint.

On a label host, opening another app's content as a page or frame redirects to
that app's label host. Other foreign content remains available for page assets
but carries `Content-Security-Policy: sandbox`. An app made of several
inscribed pages keeps one origin when it uses its site-map directory paths or
tracked versions of its origin.

## v3.8.0 keys

These keys are parsed with the defaults below. `api.operator_keys` applies
live; `upgrade.discovery` and `upgrade.discovery_address` apply to the next
upgrade discovery run. The others apply after restart.

| Key | Default | Applies | Notes |
|---|---|---|---|
| `api.operator_keys` | empty list | now | BRC-31 compressed public keys accepted for the admin API. Values are normalized and duplicate keys are removed. |
| `api.brc31_certificate_wait` | `10s` | restart | How long a BRC-31 request may wait for its in-flight certificate exchange. Valid range: `1s` through `30s`. Parked waits are capped separately at 4 per source address and 256 total. |
| `api.brc31_pending_session_ttl` | `5m` | restart | How long an incomplete BRC-31 certificate handshake remains in memory. Valid range: `1m` through `1h`. |
| `api.brc31_max_sessions` | `100000` | restart | Maximum BRC-31 sessions retained across all identities. Valid range: `1000` through `1000000`; at capacity, the node removes the oldest unproven session of the source holding the most unproven sessions (a session is proven once a signed message from its identity has verified through it), and only when none exists the least recently used session of the largest source. |
| `api.brc31_max_sessions_per_source` | a tenth of `api.brc31_max_sessions` (`10000` by default) | restart | Maximum BRC-31 sessions retained for one source: the client of the initial handshake request, found as route admission finds it, with `api.trust_proxy`. Valid range: `100` through `api.brc31_max_sessions`. At this cap a source's new session removes that source's own oldest unproven pending session, otherwise its own oldest unproven one (a session no signed message has verified through), so a client sharing the source cannot push out a proven session while an unproven one of the source is held (a client that proves sessions with a key of its own, which it may do, can still fill the source's cap with proven sessions of its own and push out another's: the per-source cap bounds that); only when every session of the source is proven does it remove a pending one, then its least recently used. It never removes another source's. At `api.brc31_max_sessions` the node removes a session from whichever source holds the most, so a client that fills its own source cannot push out a smaller source's sessions. Initial requests from a loopback, private or shared address with no trusted forwarded client share one source under the same cap. Behind a proxy not on this host's loopback, set `api.trust_proxy`: without it every session behind the proxy is unattributed (a private or shared proxy address) or counts against the proxy's own address (a public one), so all of its clients share this one cap and one client's sessions can remove the others'. |
| `api.brc31_max_sessions_per_identity` | `1000` (or `api.brc31_max_sessions` when that is lower) | restart | Maximum proven BRC-31 sessions one identity key may hold. A session is proven once a signed message from its identity has verified through it; the identity in an initial handshake request is unsigned, so a claim alone proves nothing and never counts. A session proven over the cap removes that identity's oldest proven session (by creation), never the new one and never another identity's. Unproven sessions are bounded by the per-source and node caps. An app server that holds more proven sessions on one key raises it. Valid range: `10` through `api.brc31_max_sessions`; a negative value is refused. |
| `content.isolated_host` | empty | restart | Parent DNS host for per-application content origins. It must be a lowercase hostname of at most 189 characters, with no scheme, port, or path, leaving room for the longest app label. Empty keeps the feature off. |
| `content.cache_max_bytes` | `268435456` (256 MiB) | restart | Budget for each in-memory cache: parsed content and raw transactions retained from P2P blocks. `0` disables caching; an item over one sixteenth of the budget is served but not cached, and a block over half is fetched but not kept. Entries are served from the parsed-content cache for at most 24 hours; expired entries are reclaimed as new items arrive. |
| `content.tx_folder_min_free_bytes` | `1073741824` (1 GiB) | restart | Free space that must remain before a transaction-folder write. |
| `node.contact` | empty | restart | Optional public contact in `/.well-known/x402` and `/.well-known/anvil`; an empty value omits it. |
| `node.settings_restart_hour` | unset (off) | now | UTC hour, `0` through `23` (`0` is midnight), at which the node restarts its daemon to apply saved settings that wait for a restart. Unset reads as `null`, never `0`. Applies live; it never needs a restart and never appears in `restart_needed_keys`. The restart happens at most once per UTC day, only when settings wait, the doctor has no failing row (the root-observed rows and `doctor.root_observation` do not count: a restart neither causes nor cures them), the daemon has run for an hour, and no upgrade is running; it never reboots the operating system. One hour per server can drive both the OS update timer and this setting: an OS reboot in that hour makes the node skip its own restart. See [Admin API](admin-api.md#applying-waiting-settings-at-a-set-hour). |
| `node.public_url` | empty | restart | SHIP/SLAP advertising requires `https://<host>` with no path; plain HTTP, localhost and URLs with paths are not advertisable. |
| `good_neighbour.advert_mints_per_day` | `200` | restart | Daily ceiling for minting this node's adverts. At the ceiling outbound minting stops until the next UTC day. |
| `good_neighbour.sends_per_host_per_minute` | `300` | restart | Per-remote-host ceiling for outbound overlay work. Extra discovered hosts share a bounded `other` bucket. |
| `good_neighbour.refusal_alert_percent` | `50` | restart | Doctor fails when one remote host returns HTTP 4xx/5xx for at least 20 refused sends and at least this percentage of all sends in the last hour. `0` disables the alarm. |
| `log.client_addresses` | `off` | restart | What a log line shows of a client address: `off` (none), `prefix` (IPv4 /24 or IPv6 /48) or `full`. The messaging family never logs one. See [Logging policy](../LOGGING_POLICY.md). |
| `stats.public_traffic` | `true` | restart | Shows the public traffic counters in `GET /stats` when the node is open and listed. `false` hides them. The operator view in `GET /admin/node` is unchanged. See [Counters](counters.md). |
| `net.proxy` | empty | restart | A `socks5h://host:port` proxy, without credentials, for outbound traffic. See [Proxy and Tor](proxy-and-tor.md). |
| `net.proxy_mode` | `off` | restart | `off`, `onion` (only `.onion` hosts use the proxy) or `all` (every public destination does; needs `net.proxy`). See [Proxy and Tor](proxy-and-tor.md). |
| `log.repeat_limit_per_minute` | `20` | restart | Maximum records with one message template written each minute; excess records collapse into a suppression summary. |
| `monitor.ping_url`, `monitor.fail_url` | empty | restart | Optional secret HTTP(S) monitor URLs. They are redacted by `sudo anvil config show`, never written to logs, and never appear on public routes. `POST /admin/alerts/test` (`anvil alerts test`) sends them a test; see [Admin API](admin-api.md). |
| `monitor.ping_interval` | `10m` | restart | Heartbeat interval, at least 1 minute. A heartbeat requires a recent successful header sync, matching source tip, healthy overlay, clear outbound limits, and sufficient free data-dir space. |
| `monitor.disk_floor_bytes` | `1073741824` (1 GiB) | restart | Minimum free bytes in the data directory required for a healthy heartbeat. |
| `mesh.closed` | `false` | restart | Closes the mesh even with no member peers. Effective closed mode is `mesh.closed = true` or a non-empty `mesh.allowed_peers`. New gateway installs write `true`. |
| `mesh.allowed_peers` | empty list | restart | Compressed identity public keys for mesh member peers. A non-empty list closes the mesh. Configured class peers are also admitted in closed mode. |
| `mesh.unlisted` | `false` | restart | Keeps this node out of public mesh-discovery views. |
| `mesh.private_census` | `true` | restart | Lets an unlisted node, whether its mesh is open or closed, contribute a daily anonymous tag to the public mesh census. An unlisted node is counted anonymously; a listed node, closed or open, is counted by name and sends no tag. The tag reveals continued existence and the listed-node peer set, so a stable peer set can let observers follow the same hidden node across daily rotations; it never reveals the hidden node's identity, name, address, version, height or topics. Set `false` to opt out. |
| `mesh.connection_log_max_bytes` | `8388608` (8 MiB) | restart | Size cap for the mesh connection log, `<data_dir>/mesh/connections.jsonl`. When the next event would pass the cap, the file is renamed to `connections.jsonl.1`, replacing any older one, and a new file starts, so the log never holds more than about twice the cap. **Upgrade:** a file already over the cap, such as one written by v3.10.1, is cut on the first write after the upgrade: only its last `cap` bytes, from the first whole line, are kept as `connections.jsonl.1`. `0` stops new writes to the file and leaves an existing file in place; delete it by hand if you want it gone. The recent events kept in memory for `recent_connections` in `GET /admin/node` and the public connection view are unchanged. A negative value is refused when the configuration loads. An event larger than the cap is not written to the file; the node warns once. If a rotation keeps failing (for example `connections.jsonl.1` is a directory, or the file system is read-only), the node warns once and stops writing to the file until it is fixed; the mesh is unaffected and the in-memory events stay. After a rollback to v3.10.1, `connections.jsonl.1` stays on disk, unused; delete it if you want. New files are private to the node's own user (mode `0600`); an existing file keeps its mode. |
| `[[mesh.classes]].name` | no default; required | restart | Unique, non-empty class name. |
| `[[mesh.classes]].peers` | no default; required | restart | One or more compressed public keys, optionally followed by an `@wss://` dial URL. A peer cannot also be in `mesh.allowed_peers` or another class. |
| `[[mesh.classes]].receive_topics` | no default; required | restart | One or more non-empty topics accepted from this class. |
| `[[mesh.classes]].send_topics` | empty | restart | Whitespace-free topic prefixes that permit sending to this class; empty sends nothing. It requires an explicit `exposure`. |
| `[[mesh.classes]].send_deny_topics` | empty | restart | Whitespace-free topic prefixes denied even when `send_topics` matches. |
| `[[mesh.classes]].exposure` | `private` when omitted without `send_topics` | restart | `private` or `public`; an explicit empty value is invalid, and a class with `send_topics` must choose one. |
| `[[mesh.classes]].rate_per_sec` | `5` when zero or omitted | restart | Receive rate for the class; it must be finite and non-negative. |
| `[[mesh.classes]].rate_burst` | `50` when zero or omitted | restart | Receive burst for the class; it must be non-negative. |
| `spent.unspent_ttl` | `30s` | restart | Positive duration for cached unspent answers. |
| `spent.rate_per_min` | `30` | restart | Per-client limit for the verified spent-status route. |
| `bsv.default_seeds` | `true` | restart | Appends the default header peers; false requires `bsv.nodes`. |
| `bsv.network` | `mainnet` | install (root-only base-file key; the data dir records it at first start) | `mainnet` or `testnet`; any other value is refused at load. Selects every per-network default (P2P magic and seeds, genesis and header rules, address version byte, wallet and overlay network, chaintracks and x402 labels, default topic, providers, broadcasters and trackers); on testnet the release defaults are empty. On testnet only, a value of mainnet's in another key is refused; mainnet refuses none. See [network.md](network.md). |
| `overlay.builtin_topics` | all five canonical built-ins | restart | Names from `tm_uhrp`, `tm_users`, `tm_identity`, `tm_kvstore`, and `tm_messagebox`; an empty list is allowed. Omitted built-ins are not hosted, but their names remain reserved for declarations. |
| `overlay.uhrp_legacy_admit` | `true` | restart | `true` admits a new legacy `OP_FALSE OP_RETURN "UHRP"` advert into `tm_uhrp` from `/submit` or `/overlay/submit`, as v3.10.1 did; BRC-26 defines only the signed PushDrop advert, so each such answer carries `X-Overlay-Notice: uhrp_legacy_deprecated`, doctor row `overlay.uhrp_legacy` (always `ok`) counts them since start, and v4 will refuse them by default. `false` is a per-node filter on direct submits only: the answer is an empty admission with `X-Overlay-Notice: uhrp_legacy_refused`, GASP still brings in legacy adverts that no submit delivered (a peer-forwarded submit counts and is refused exactly like a direct one), a refused transaction stays out even if the key is later set to `true` or it arrives again by GASP, and a resubmit of it gets no notice. Adverts already stored stay served; canonical BRC-26 adverts are never affected. Before rolling back past v3.10.2, unset `overlay.uhrp_legacy_admit` (`anvil config unset`) or set it in the base TOML instead: the settings overlay is strict, so an older release that does not know the key ignores the whole `settings.toml`. |
| `overlay.topic_max_bytes` | `268435456` (256 MiB) | restart | Per-declared-topic quota, applied to the declared index and to stored outputs: their transaction BEEF, plus an allowance for each output's record and index entries (780 bytes plus 6 for each byte of the topic name) on outputs stored by v3.10.2 or later. Outputs stored before the upgrade count by their BEEF alone, as before. Valid range: 16 MiB through 1 TiB. |
| `overlay.topic_quota_warn_percent` | `80` | restart | Stored-bytes percentage at which a declared topic is reported near quota in doctor and logs a one-time warning. Valid range: 50 through 99. |
| `overlay.publish_topics` | empty list | restart | Names to publish as SHIP (`tm_*`) or SLAP (`ls_*`) advertisements at `node.public_url`; it publishes exactly hosted names in the list, including when the node is closed or unlisted. It requires an HTTPS `node.public_url`. The node logs once at startup that these names and URL are published on-chain under its identity key. It also decides whether storage lists its files: a non-empty list that names `tm_uhrp` gives each stored file a UHRP advert at `node.public_url`; a non-empty list without it gives none; an empty list gives them on a public node only (no `overlay.named_peers`, `mesh.unlisted = false`). Either way the node must host `tm_uhrp`: `overlay.builtin_topics` unset (every built-in) or naming it. See [Listing files](storage.md#listing-files). |
| `overlay.gasp_max_graph_nodes` | `256` | restart | Most outputs one GASP root may request (the count is of outpoints, so a transaction that spends many outputs of one parent counts that parent once per output). A root whose dependency graph needs more is refused and skipped, and the sync moves on. Valid range: 16 through 4096. |
| `overlay.gasp_max_graph_bytes` | `33554432` (32 MiB) | restart | Most one GASP root may fetch, counted as the replies arrive (the transaction as sent in hex, plus a fixed overhead per node and input), and most the finalizing step may rebuild for it. A root over the limit is refused and skipped. The count is per output requested, so a transaction spending many outputs of one large parent can be refused below its real BEEF size, and any single dependency over about 16 MiB raw (about 32 MiB raw at the 64 MiB maximum) is always refused. Valid range: 1048576 through 67108864. |
| `overlay.gasp_peers` | `"mesh"` | restart | Scope for outbound GASP discovery on hosted topics. `mesh` reads the node's own SHIP records to find mesh peers without an outside lookup. `mesh` pulls from SHIP hosts whose identity is known through a signed mesh heartbeat or live gossip connection in the public mesh view. `ship` pulls from every discovered SHIP host for each topic. Both skip this node by URL and identity key. Either way, the hosts found are advertised by other nodes, so the node reaches them as public destinations (`https` only, public addresses only, the resolved address checked at the dial, every redirect hop judged the same way), except the overlay URL announced by a peer you named: one whose BRC-31 identity key is in `mesh.allowed_peers` or a `mesh.classes` peer entry, or one on a connection this node dialed to an endpoint in `mesh.seeds`, `peers.seeds` or a `mesh.classes` peer URL (a connection the peer opened never names it by endpoint; the mesh itself dials `mesh.seeds` and class peer URLs, not `peers.seeds`; the release's default seed names no one when written as the installer writes it or in a spelling that folds to it (case, `ws`/`wss`, its default port, a trailing dot, a query, a doubled slash), while an IP address, another name for that host or another port names its peer; to name that node, write its identity key in `mesh.allowed_peers`, which closes the mesh as a side effect; prefer `wss://` seeds). The URL is read only from the advert in this node's own SHIP store, never from another node's `ls_ship` answer, and it stays trusted at exactly its announced scheme, host and port while you keep naming the peer. The same holds for every other overlay host learned from a tracker's answer or an advertisement. A host you name in `overlay.named_peers`, `overlay.ship_trackers` or `overlay.slap_trackers` is trusted at the origin you wrote (scheme, host and port; the default port is filled in), not at other ports of the same host. Naming a host this way has side effects: `overlay.named_peers` switches the node to closed (named-peer) mode, and `overlay.ship_trackers` and `overlay.slap_trackers` replace the default trackers. See `docs/operator/proxy-and-tor.md`. The `tm_ship` and `tm_slap` tracker lists and named-peer mode keep their own peer selection. |
| `overlay.gasp_max_run_bytes` | `1073741824` (1 GiB) | restart | Most node bytes one GASP sync run fetches from its peers, over all peers, topics and pages, counting the bytes of every node reply, including one that fails or is not the node asked for (a node shared by several roots of a page counts once while the page cache still holds it). Past it the run ends as it does at its time limit: no peer is backed off, and the next run continues from the saved cursors; a page whose roots never admit is read again by the next run, the same as at the time limit. The per-root limit `overlay.gasp_max_graph_bytes` is separate. Valid range: 67108864 (64 MiB) through 1099511627776 (1 TiB). |
| `overlay.gasp_peer_requests_per_sec` | `5` | restart | Maximum outbound GASP HTTP requests per remote authority, shared by every topic and sync run. The initial page and node requests all count. The initial burst is up to the configured rate rounded up; `0` disables this limit. Valid range: 0 through 10000. |
| `overlay.gasp_sync_backoff_max_secs` | `86400` (24 hours) | restart | Cap on how long GASP sync skips one peer and topic pair whose pull failed, or returned a full page without moving its cursor. The skip starts at one `overlay.gasp_sync_interval_secs` and doubles with each failed attempt up to this cap; a pull that makes progress or catches up clears it. Skipped pairs get no request at all, and each failed attempt logs one warning. The state is in memory, so a restart retries every pair once. Valid range: 60 through 604800 (7 days); a value below the sync interval skips one interval at most. |
| `bsv.dial_timeout`, `bsv.read_timeout`, `bsv.large_tx_read_timeout`, `bsv.write_timeout` | `10s`, `30s`, `120s`, `10s` | restart | Bounds respectively: 1s–60s, 5s–10m, 10s–30m, 1s–2m. |
| `bsv.header_peer_timeout` | `15s` | restart | Bounds: 1s–2m. |
| `gateway.api_ips` | `[]` | restart | Up to four distinct public IPv4 or IPv6 literals for the gateway API. Write IPv6 without brackets. A gateway with API IPs can omit `gateway.api_host`. With API IPs set, an IP in `node.public_url` must use `https://` and be in this list; without them, an IP `public_url` loads as before. |
| `gateway.ip_tls` | `""` | restart | Set to `"acme"` to issue and renew certificates for the API IPs. Requires gateway mode, `gateway.api_ips`, an HTTP listener reachable on port 80 and `gateway.acme_accept_tos = true` for issuance. |
| `gateway.ip_acme_directory` | `https://acme-v02.api.letsencrypt.org/directory` | restart | HTTPS ACME directory for IP certificates. |
| `gateway.ip_acme_profile` | `shortlived` | restart | Issuance profile for IP certificates. Use lowercase letters, digits, underscores or hyphens. |
| `gateway.txt_rate_per_sec`, `gateway.txt_rate_burst`, `gateway.site_rate_per_sec`, `gateway.site_rate_burst` | `5`, `20`, `50`, `200` | restart | Bounds respectively: 0.1–1000, 1–10000, 0.1–10000, 1–100000. |
| `gateway.txt_lookup_timeout`, `gateway.txt_negative_ttl`, `gateway.txt_cache_entries` | `3s`, `1m`, `10000` | restart | Bounds respectively: 500ms–30s, 1s–24h, 100–1000000. |
| `gateway.scope_scan_timeout`, `gateway.scope_retry_ttl` | `2m`, `1m` | restart | Bounds respectively: 5s–10m, 5s–1h. |
| `gateway.scope_max_depth`, `gateway.scope_max_outpoints`, `gateway.scope_max_bytes` | `4`, `2000`, `33554432` | restart | Site-scope walk bounds. Valid ranges respectively: 1–16, 100–200000, 1048576–1073741824. Per-site overrides may replace any of these values immediately. |
| `gateway.index_max_origins`, `gateway.index_max_outpoints`, `gateway.index_poll_interval` | `1000`, `200000`, `30s` | restart | Bounds respectively: 1–100000, 1000–10000000, 5s–1h. Scoped roots are counted in order: explicit `content.allow_origins`, the effective `api.explorer_origin` fallback, tracked origins, then gateway site roots. With `gateway.index_max_origins = 1` and no explicit allowlist entries, the explorer fallback can take the only slot. |
| `gateway.registration_per_identity`, `gateway.registration_total` | `10`, `1000` | restart | Bounds respectively: 1–1000, 1–1000000. |
| `envelopes.max_topic_bytes` | `256` | restart | Longest topic the node stores. A longer one is refused (POST /data answers 422; gossip and catch-up drop it). Valid range: `16` through `4096`. Stored envelopes are not deleted. `envelopes.max_durable_store_mb` also counts the index and origin entries of durable envelopes stored by v3.10.2 or later; envelopes stored before the upgrade count by the envelope alone, as before, for as long as the node keeps them (a durable envelope is kept, so it does not convert; one replaced by a different envelope under the same key is counted in full), so an upgrade does not fill the store. A rollback to v3.10.1 and back keeps this: the marks of the counted envelopes are kept in their own keys, which v3.10.1 leaves alone, and the origin records stay the form v3.10.1 reads, so no envelope stored on v3.10.2 is demoted to members-only. |
| `envelopes.max_future_skew_secs` | `600` | restart | How far past its receive time an envelope's timestamp may sit before the node refuses it (POST /data answers 422; gossip and catch-up drop it). Valid range: `60` through `86400`. A timestamp of `0` is still accepted. Stored envelopes are not deleted. |
| `api.app_payments.topic_rule_signers` | empty list | restart | Entries of the form `<topic>=<33-byte compressed public key hex>`. Each names the one signer whose envelopes set that exact topic's payment or token rule, replacing a rule-setter the node learned. A topic appears at most once and may be any non-empty string an envelope can carry. The signer must be a compressed key on the curve. The node applies the entries at boot as permanent operator pins (the signer's later rule envelopes, durable or ephemeral, still update the rule); `anvil topic-rule set` and `clear` change a pin live, and a clear is undone at the next boot while the entry stays in the config. Removing an entry leaves its operator pin in place until `anvil topic-rule clear TOPIC`. |
| `content.cache_ttl`, `content.fetch_timeout` | `24h`, `15s` | restart | Bounds respectively: 1m–720h, 1s–2m. |
| `content.track_interval`, `content.track_retry_max`, `content.credential_cache_ttl` | `30s`, `30m`, `10m` | restart | Bounds respectively: 5s–1h, 1m–24h, 1m–24h. |
| `mesh.bond_cache_ttl`, `mesh.bond_request_timeout` | `1h`, `10s` | restart | Bounds respectively: 1m–24h, 1s–60s. |
| `spent.request_gap`, `spent.backoff_max`, `spent.request_timeout`, `spent.unconfirmed_ttl` | `1s`, `5m`, `15s`, `60s` | restart | Bounds respectively: 100ms–60s, 5s–1h, 1s–2m, 5s–1h. |
| `broadcast.request_timeout`, `broadcast.walk_timeout`, `broadcast.cooldown` | `30s`, `60s`, `60s` | restart | Bounds respectively: 1s–5m, 5s–10m (and at least request), 0–1h; zero cooldown means no cooldown. |
| `api.sse_heartbeat`, `api.proof_refresh_interval` | `25s`, `1m` | restart | Bounds respectively: 5s–5m, 10s–1h. |
| `content_sources.<source>.rate_per_sec`, `burst`, `request_timeout`, `cooldown_min`, `cooldown_max` | source-specific | restart | Bounds: 0.1–1000, 1–10000, 1s–2m, 1s–1h, and cooldown_max from cooldown_min through 24h. Every source defaults to burst 1. |
| `content_sources` | built-in provider defaults | restart | Table of per-source policies. |
| `upgrade.discovery` | `hosted_then_chain` | now | `hosted_then_chain` uses the hosted signed release first and scans the chain only when that answer fails; `hosted` disables the fallback; `chain` scans only the chain. At start the node checks the hosted release source (the GitHub releases API) once, to log "update available", unless this is `chain`; `net.proxy` routes that check. |
| `upgrade.discovery_address` | compiled release-key address | now | Mainnet P2PKH address whose confirmed history carries one-satoshi release markers. Changing it changes only where discovery looks; every candidate still requires a compiled-key signature. |
| `api.endpoint_prices`, `api.nonce_pool_size`, `api.payment_satoshis` | existing defaults | restart | Existing API route policy settings. |
| `api.explorer_origin` | empty (installer writes the release origin) | restart | Fallback outpoint for `/explorer`. Any configured value that matches a previous release default after normalization follows the current default. Set `explorer_origin = ""` to turn off the fallback. In scoped mode, the effective fallback outpoint is included in the content allowlist. |
| `api.explorer_publisher` | release publisher key | restart | Compressed public key in hex for the explorer catalog name. Set `explorer_publisher = ""` to turn off the catalog pin and skip catalog lookup for that name. |
| `api.app_publishers` | `[]` | restart | Pins other app names to publishers. Each entry is `<name>=<compressed public key hex>`. Names are case-insensitive and must be unique. |
| `api.require_mempool`, `api.x402_mint_burst`, `api.x402_mints_per_minute`, `api.x402_proof_scheme` | legacy | restart | Accepted for backward compatibility. |

`overlay.topic_max_bytes` bounds each declared topic twice: its lookup index
and its stored-output bytes. The stored-bytes side counts each transaction's
BEEF once per topic plus an allowance for each stored output's record and index
entries (780 bytes plus 6 for each byte of the topic name), so a transaction
with many small outputs counts what it writes. The allowance applies to outputs
stored by v3.10.2 or later; outputs stored before the upgrade are counted as
they always were, by their BEEF alone, so an upgrade does not move a topic
toward its cap and refuses nothing. `bytes` stays the BEEF bytes alone;
`charged_bytes` and `used_percent` are measured on the whole count, and `charged_bytes` is an upper bound on the disk the topic uses, not a measure of it, and
`legacy_outputs` is how many stored outputs are counted without the allowance
(it falls as those outputs are removed). A fresh node counts every
output. A rollback to v3.10.1 and back keeps the accounting: v3.10.1 reads every
counter and record this version writes, and when this version starts again it
recounts each declared topic from its stored records, so an output that v3.10.1
rewrote (it drops the allowance mark) is counted without the allowance, and
`legacy_outputs` can be higher than before the round trip. At or
over the cap, new admissions to the topic are refused; nothing is deleted, and
`anvil doctor` warns. Submits that race the check can each overshoot the cap by
one transaction, because no lock is held on the admission path. `GET
/admin/topics` and `sudo anvil topic list` show each declared topic's outputs, bytes
and quota. A declared namespace is current only after a completed
seed or `anvil topic reindex`. Each canonical submit, GASP graph commit, or
advertisement sync is one attempt with its own token. Before storage can change,
the node persists an intent with that token. A completed index mutation retires
only the matching transition kind, transaction, and attempt token. An error or
recovered panic reconciles only that attempt: a landed storage change marks the
namespace dirty before its intent is retired, while an unapplied change retires
cleanly. If an attempt returns with an index change unfinished, the namespace is
marked for reindex before the record is deleted. Concurrent attempts for the
same transaction and other transactions at the same outpoint preserve
separately owned intents.

An intent survives a process stop as a durable record; the next boot marks that
namespace for reindex and reports `reindex_suggested`, including when the stop
happened before storage changed.
The warning is visible in `GET /admin/topics`, `/status`, and doctor output while
serving and admission continue. Stop the daemon and run
`anvil topic reindex MANAGER`; a completed rebuild clears dirty state and pending
intents and writes the completion marker together.

`[[mesh.classes]]` has no default entries. Unknown fields in a class are
rejected. A zero `rate_per_sec` or `rate_burst` selects its default; negative
values are invalid. A class without `send_topics` receives no application
frame. Data first received from a private class is available to members and
private classes but is not pushed or served in catch-up to open peers or public
classes. Set `exposure = "public"` when a class carries a public feed that may
continue to public mesh destinations.

If `anvil topic prune` is interrupted, run it again before adding the topic back.

## v3.10.2 certificate-gated paid route keys

| Key | Default | Applies | Notes |
|-----|---------|---------|-------|
| `certgate.payments.paths` | `[]` (off) | restart | Paid routes that require a current `[certgate]` admission before any payment step. Same path keys as `api.endpoint_prices`, checked against the paid-route catalog; needs `[certgate]` certifiers and types. Once non-empty, the node is certificate-only for BRC-31: the handshake asks every client for the certificate set, and a BRC-31 client without a matching certificate can't use any BRC-31 route on the node (it waits out `api.brc31_certificate_wait`, default `10s`, and gets `408 CERTIFICATE_TIMEOUT`). Plain HTTP routes and x402 payment without BRC-31 are unaffected. The config warnings and `anvil doctor` say so while it is set. See [certificate-gated paid routes](../API_REFERENCE.md#certificate-gated-paid-routes-v3102). |

```bash
sudo anvil config set 'certgate.payments.paths=["/tx/{txid}/beef","/broadcast"]'
```

The same assignment works as `--set` on install.

## v3.10.2 alert key (`[ops]`)

A node nobody is watching can still tell its operator it is in trouble. The
alert webhook is operator-only, off by default, carries no app data and needs no
knowledge of what apps send.

| Key | Default | Applies | Notes |
|-----|---------|---------|-------|
| `ops.alert_webhook_url` | empty (off) | restart | Secret URL. When a doctor row's status changes between `ok`, `warn` and `fail`, including recovery to `ok`, the node POSTs one small JSON body here. See below. `anvil alerts test` sends it a test; see [Admin API](admin-api.md). |
| `ops.alert_label` | empty (no label) | restart | A private name for this server, 1 to 64 printable ASCII characters (0x20 to 0x7E), trimmed of spaces. Carried only as `"label"` in the alert webhook body. See below. |

A saved change shows in `restart_needed_keys` until the node restarts. The URL
is a secret, because webhook URLs carry tokens. It must be `https`; `http` is
accepted only for a loopback host (`localhost`, `127.0.0.0/8`, `::1`), for local
testing. Any other value is refused when the configuration loads, with the fixed
message `ops.alert_webhook_url must be an https URL; http is accepted only for a
loopback host`, which never repeats the value. The URL is redacted as `<set>` in
`GET /admin/settings`, `anvil config show` and `anvil config get`, never written
to a log, never put in a doctor row, and never shown on a public route.

**Alert label.** `ops.alert_label` tells alerts from several servers apart
without the public `node.name`. It is a name, not a secret, so `GET
/admin/settings` and `anvil config show` list it as written. It is used only in
the webhook POST body, for real alerts and for the test from `POST
/admin/alerts/test`, as an extra `"label"` field that is present only while the
setting is set; `node` is unchanged and a node without a label sends exactly the
body shown below. It is never in mesh gossip, SHIP adverts, heartbeats,
`/health`, `/status`, the manifest, x402 answers, any public route or any log
line. Set it with `PATCH /admin/settings`, `anvil config set|unset` or install
`--set`; it applies on restart and shows in `restart_needed_keys` until then. A
value that is not 1 to 64 printable ASCII characters (a control character such
as a tab, or any non-ASCII character, included) is refused by `PATCH` and
`anvil config set` with the settings route's usual 400 and by install `--set`;
a bad value already in a file is ignored at load with a warning, so a node
still boots.

A dead server is caught by the node's heartbeat, `monitor.ping_url` and
`monitor.fail_url` (see `monitor.*` above): an external monitor alerts on its
silence. The webhook covers the other case, a doctor row that turns `warn` or
`fail`, or recovers, while the node is up.

The node makes the call through the same network layer as every other URL the
operator configures (the trusted-endpoint client, so `net.proxy_mode` applies).
It never follows a redirect, so a token URL is only sent where you wrote it. The
request has a 10 second timeout and the answer is read up to 4 KiB and dropped.
A 2xx answer is a success; anything else counts as a failed attempt.

**Alert webhook.** The node evaluates the doctor rows every 15 minutes, from the
same collection `GET /admin/doctor` serves, plus one pass a minute after boot.
Each pass runs that whole collection, which includes its outbound checks (the
latest-release lookup, ARC policy and chain-info probes, mesh-seed probes, DNS
and peer checks, all answered from the doctor's own short caches where they
have one), so it is not run oftener than a row may post. For each row id it
POSTs, with
`Content-Type: application/json`, exactly this body and nothing else:

```json
{"node":"my-node","row":"wallet.balance","status":"warn","summary":"check needs attention","at":"2026-12-22T10:00:00Z"}
```

`node` is `node.name`, and is left out when the name is empty. `label` is
`ops.alert_label` and is left out when it is not set. `row` is the
doctor row id. `status` is `ok`, `warn` or `fail`. `summary` is fixed text chosen by
`status`: `check is failing`, `check needs attention` or `check is back to
normal`. It never carries a row's own text, so no transaction id, outpoint,
topic, host or number from a doctor row is sent. `at` is the time of the POST, RFC 3339 in UTC.
There are no addresses, keys, paths, raw errors or peer lists. A row id with
several items (one per host, say) is one row here, at its worst status.

- **Rate limit.** At most one POST per row per 15 minutes, counting a failed
  attempt. A change inside the window is held, and the next allowed POST carries
  the status the row has then. A row that is back to the status you last
  received before the window ends sends nothing.
- **Boot.** The first evaluation, one minute after boot, sends nothing for rows
  already `ok`. It sends a POST for rows already `warn` or `fail`.
- **A POST that failed** is not marked as delivered; it is tried again once the
  15 minutes have passed, if the row still differs from what you last received.
- A row that cannot be observed (unavailable or root-only) is skipped, so a
  failed probe never reads as a recovery.
- A row that leaves the report has recovered. Rows the doctor reports only
  while they have something to say (the node-post wallet row, advert
  retention, certificate-gated payments) are left out once they resolve; the
  node posts that row's recovery (`ok`) under the same rate limit, and a later
  incident posts again. A collection that did not finish (an error, a
  timeout, an empty result) changes nothing.
- A side-car removed from the node leaves the report too, so its row posts
  `ok` once, although the side-car was removed rather than recovered.
- A change reaches the relay within about 15 minutes. It can take about 30
  when a pass is skipped (a collection that did not finish) or when more rows
  changed at once than one pass sends.
- The `ops.alert_webhook` row itself never raises an alert.

Email or chat comes from any webhook relay that accepts a JSON POST.

```bash
sudo anvil config set ops.alert_webhook_url=https://relay.example/hook/your-token
```

Restart the node to apply it.

**Doctor row.** While `ops.alert_webhook_url` is set, `GET /admin/doctor`
carries the `ops.alert_webhook` row: `state` is `ok` or `failing`; a failing row
is a `warn` with a fixed `last_error` code (`status` for a non-2xx answer, or a
network class such as `timeout`, `dns`, `connect`, `tls`). It is `failing` while
any row's latest POST failed and has not since succeeded (or the row no longer
needs one), so another row's successful POST never hides it; it is `ok` only
when every pending notification is delivered. A test from `anvil alerts test`
also sets `last_error` when it fails and clears it when it succeeds, unless a
real alert is still owed. With the key unset the row is absent and
every answer is unchanged. A failing webhook never makes the node unhealthy.

## v3.10.2 peer-silence watch keys

| Key | Default | Applies | Notes |
|-----|---------|---------|-------|
| `ops.watch_peers` | `[]` (off) | restart | Mesh peer identity keys to watch: compressed public keys in hex, 66 characters each, at most 64. Each entry is trimmed and checked when the configuration loads; a bad one, or a list over 64, is refused with a fixed message that does not repeat it. Case is ignored and repeats count once. **This node's own key is skipped**, so one list of every server can be pasted on every server. Each watched key must be a direct mesh peer of this node: a key that is only reachable through other nodes, or that `mesh.max_peers` or a closed mesh keeps out, warns once the limit passes. Empty, or holding only this node's key, means no watch and no `mesh.peer_silence` doctor row. With a list set and no mesh running, the row is `skipped` (`not_applicable`). The list is never served on a public route. |
| `ops.peer_silence_after` | `15m` | restart | How long a watched peer may go with no live mesh connection, and no frame from it, before the doctor calls it silent. A Go duration from `2m` to `24h`; a value outside that range is refused. No peer is silent within this long of the node's own start. A watched box that dies behind a half-open connection is seen only after the transport drops that connection, so detection is this limit plus the transport's own timeout. |

While a watched peer is silent, the operator doctor (`GET /admin/doctor`,
`anvil doctor`, `anvil doctor --report-json`) shows a `mesh.peer_silence` row
with status `warn`, the count of watched and of silent peers, and the silent
peers' identity keys; it is `ok` when none is silent. A reconnect clears it.
The last time each watched peer was seen is kept in memory only, so a restart
starts every watched peer's clock again. The row is for the operator: side-car
scoped calls and public routes never carry it.

```bash
sudo anvil config set 'ops.watch_peers=["02a1...", "03b2..."]'
sudo anvil config set ops.peer_silence_after=30m
```

The same assignments work as `--set` on install. Both keys apply after a
restart.

## v3.11.0 gateway site config settings

| Key | Default | Applies | Meaning |
|---|---|---|---|
| `gateway.site_config` | `"on"` | restart | Accepts `"on"` or `"off"`. With `"off"`, sites serve map entries without site config fallbacks or headers. |
| `gateway.site_config_sites` | `[]` | restart | Explicitly enables site config for entries in the first-start inventory. Accepts up to 64 unique lower-case domains or `<64hex>_<n>` origins, in sites-file form. |

After upgrading, when a publisher already has a config file for an
existing site, set the list and restart the node. Replace `<site-entry>`
with the existing sites-file entry and include any other existing sites
that should keep their enablement.

```sh
anvil config set 'gateway.site_config_sites=["<site-entry>"]'
```

## v3.11.0 site watch settings

| Key | Default | Applies | Notes |
|-----|---------|---------|-------|
| `ops.watch_sites` | `[]` (off) | restart | Up to 16 site entries, with at most 128 gateway addresses in total. An empty list disables the site and name checks. |
| `ops.watch_doh` | `[]` (off) | restart | Up to eight unique HTTPS DNS-over-HTTPS endpoints without userinfo, query or fragment. The name check needs endpoints on at least two distinct hosts. |
| `ops.watch_interval` | `15m` | restart | Time between site and name check passes, from `5m` through `24h`. |
| `ops.watch_files_per_pass` | `32` | restart | Number of files sampled per gateway per pass, from 1 through 512. |
| `ops.watch_version_hold` | `24h` | restart | Hold for an unacknowledged new version, from `1h` through `720h`. With a webhook configured, the hold runs from delivery. |

Each site has a unique lowercase DNS `name` with at least two labels and at
most 253 bytes, plus one to eight unique unicast IP literals in `addrs`.
An optional `origin` identifies the content as `txid_vout`. Leave it out for
a DNS-only entry. The optional `paths` list defaults to `["index.html"]`.
Use `paths=[]` to check only the paths included in every pass. The list takes
up to 64 map keys, each at most 512 bytes, with no leading slash or control
characters.

```bash
sudo anvil config set 'ops.watch_sites=[{name="www.example.org", addrs=["203.0.113.5"], origin="0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef_0"}]'
sudo anvil config set 'ops.watch_doh=["https://dns-a.example.org/dns-query", "https://dns-b.example.org/dns-query"]'
```

The settings are operator-only and can also be set via installer `--set`
and `PATCH /admin/settings`. The webhook tracks each site's alerts
independently. If several versions arrive within the minimum webhook
interval, one POST can cover them. The body retains the same fields for
every webhook, and the watch status shows the affected site and its epoch.

Use `anvil watch status` to list watched versions, `anvil watch status --json`
for the [operator API response](admin-api.md#watched-site-versions), and
`anvil watch ack <name> <outpoint>` to acknowledge the latest observed version.

| Status `code` | Meaning |
| --- | --- |
| Empty | The version state has no additional condition. |
| `not_tracked` | The tracker has no observation for the origin. |
| `tracker_error` | The tracker read failed or did not complete. |
| `alert_undelivered` | The webhook has yet to deliver the warning and it remains active beyond the hold. |
| `state_unwritten` | The version change is visible in memory and its write will be retried. |
| `delivery_unwritten` | The webhook received the warning and the receipt write will be retried. |
| `state_unsure` | The state file was replaced and its directory sync did not confirm durability. |

If every write to the data directory fails and the node restarts after
observing a new version but before delivering its warning, that one pending
warning can be lost.

## v3.10.2 root observation key

| Key | Default | Applies | Notes |
|-----|---------|---------|-------|
| `ops.root_observation` | `true` | now | Lets root's doctor timer (`anvil_doctor_observe.timer`, every 15 minutes) write this node's root observation file, which fills the root-only rows of `GET /admin/doctor`. Root reads the key, from the TOML or the settings overlay, at each timer run, so a change takes effect at the next run with no restart. `false` makes the next run remove this node's file; the rows then read `root-only` and the `doctor.root_observation` row is absent, as on a node without the timer. |

```bash
sudo anvil config set ops.root_observation=false
```

The same assignment works as `--set` on install and through
`PATCH /admin/settings`.

## v3.10.2 side-car journal keys

| Key | Default | Applies | Notes |
|-----|---------|---------|-------|
| `sidecar.events_max` | `1000000` | restart | Most events the side-car event journal keeps; the oldest go first. 1,000 to 100,000,000; 0 keeps the default. |
| `sidecar.events_retention_days` | `7` | restart | Longest an event is kept. 1 to 90; 0 keeps the default. |
| `sidecar.events_queue` | `10000` | restart | Events waiting for the journal writer before more are dropped and counted. 100 to 100,000; 0 keeps the default. The queue is allocated whole at the first grant, so the bound keeps it to about 2.4 MB. |

`overlay.advertise_interval_secs` is bounded to seven days (604,800) because
the advertiser doubles it, and a huge value overflows. A larger value is used
as 604,800 and a negative one as the default 1,800, each with a fixed
configuration warning; the node still boots and the settings overlay is kept.
The same assignments work as `--set` on install. The per-entry limits (`control_rate`, `client_rate_per_min` and the
rest) are fields of a side-car entry: see `docs/operator/sidecars.md`.

## v3.10.0 keys

This release adds three TOML keys. Each applies on restart.

- [`mesh.closed`](mesh-classes.md#configuration) defaults to `false` and can
  close a mesh before it has any members. A non-empty `mesh.allowed_peers`
  continues to imply closure. A new gateway install sets `mesh.closed = true`.
- [`storage.allow`](storage.md#who-may-store) defaults to `"open"`. The
  `"operator"` and `"listed"` modes use the same admission rules as the relay.
- [`storage.allowed_identities`](storage.md#who-may-store) defaults to an empty
  list and holds the compressed public keys admitted in `"listed"` mode.

Side-car configuration lives in JSON files in the data directory.
See the [side-car registry](sidecars.md#configure-the-registry).

## v3.9.1 backup-home keys

| Key | Default | Applies | Notes |
|---|---|---|---|
| `messaging.backup_homes` | `true` | restart | Accepts owner-signed home sets on an open mesh. Records and copies go only to the one to three named homes. |
| `messaging.backup_home_peers` | `32` | restart | Maximum simultaneous on-demand connections used for co-home catch-up. Valid range: `1` through `1024`; ordinary mesh connections do not consume this allowance, and claims are not refused when every slot is busy. |
| `messaging.backup_home_new_owners_per_hour` | `20` | restart | Maximum new backup-home owner identities accepted per client address in a rolling hour on an open mesh. Valid range: `1` through `10000`; existing owners can still renew, move, or release a claim. Closed meshes do not apply this address allowance. |
| `messaging.private_home_max_members` | `10000` | restart | Most members one home set may list. Valid range: `1` through `1000000`. |
| `messaging.private_home_max_ttl` | `2592000` (30 days) | restart | Longest lifetime of a home record, in seconds. Valid range: `3600` through `7776000`. |
| `messaging.private_homes` | `false` | restart | Keeps the existing closed-mesh home-set behavior and requires non-empty `mesh.allowed_peers`. |
| `messaging.max_inbox_messages` | `5000` | restart | Maximum stored messages per recipient across all boxes. An explicit `0` disables the count limit. |
| `messaging.ttl_seconds` | `604800` (7 days) | restart | How long a message is kept at the recipient's home. Acknowledgement tombstones, and the age a forwarded copy may have when it arrives, use the larger of this and 3600 seconds: a value under an hour does not shorten them. A forward signed more than that long ago, or with a signed time of 0, is dropped and counted in the operator-only `messages_forward_stale`. |
| `messaging.max_inbox_bytes` | `67108864` (64 MiB) | restart | Maximum stored message body bytes per recipient across all boxes. An explicit `0` disables the byte limit. |

An inbox already over either cap keeps its messages and refuses new sends
with HTTP 429 `ERR_INBOX_QUOTA_EXCEEDED` until acknowledgement or expiry
frees enough room.

An owner advertises every home through its own `tm_messagebox` records. A
sender tries one advertised home and moves to the next on connection or send
failure; it does not need to send to every home. The receiving home copies the
message to the other named homes, and reconnect anti-entropy catches up missed
messages, acknowledgements, queue/feed setup, feed posts, deletions and
revocations under the owner's normal quotas. Queue message IDs and feed post IDs
stay the same at every home. Setup versions prevent stale changes from undoing a
newer rotation, revocation or delete; only secret hashes travel, and operator
suspension remains local to each node.

Open-mesh home records are targeted, not gossiped: an unnamed third node gets
neither the record nor a message copy. On a closed mesh, data that entered
through the closed network is never copied to a public-class node, even when
the owner names it. The claim response's `recordRoute.closedToPublic` and
`withheldHomes` fields report that restriction.

## v3.9.1 capability box keys

`[capbox]` configures capability queues (see "Capability queues" in
`docs/API_REFERENCE.md`). All keys apply after restart. The per-queue values are
the defaults a new queue gets and the ceilings an owner may lower them to.

| Key | Default | Applies | Notes |
|---|---|---|---|
| `capbox.enabled` | `true` | restart | Serves `POST /q/{id}`, the `/queues/*` owner routes and `/admin/boxes`. Off, they answer 404 `ERR_QUEUES_DISABLED`. |
| `capbox.rotation_grace_seconds` | `600` | restart | How long a secret replaced by a rotation keeps working. `0` selects the default. Valid range: `1` through `604800`. |
| `capbox.max_boxes_per_owner` | `32` | restart | Queues one owner may hold. Revoked or expired queues still holding messages count until those messages are acknowledged or expire. Valid range: `1` through `10000`. |
| `capbox.owner_max_bytes` | `67108864` (64 MiB) | restart | Body bytes all of one owner's queues may hold together. Valid range: 1 MiB through 1 TiB. |
| `capbox.box_rate_per_minute` | `60` | restart | Sends per minute one queue accepts. Valid range: `1` through `6000`. |
| `capbox.box_max_messages` | `1000` | restart | Messages one queue may hold. The messagebox pair quota (`messaging.max_pair_messages`) also applies. Valid range: `1` through `1000000`. |
| `capbox.box_max_bytes` | `16777216` (16 MiB) | restart | Body bytes one queue may hold. The messagebox pair quota (`messaging.max_pair_bytes`) also applies. Valid range: 1 MiB through 1 TiB. |
| `capbox.default_message_box` | `queue` | restart | The message box a queue delivers to unless its owner picks another. At most 128 bytes of UTF-8 with no control characters. |

Claim pools use the same `[capbox]` table and the same `capbox.enabled` switch.
Their limits:

| Key | Default | Applies | Notes |
|---|---|---|---|
| `capbox.pools_per_owner` | `16` | restart | Pools one owner may hold. Valid range: `1` through `1000`. |
| `capbox.pool_max_items` | `1000` | restart | Single-use items one pool may hold. Valid range: `1` through `100000`. |
| `capbox.pool_max_item_bytes` | `16384` (16 KiB) | restart | Bytes in one item or fallback. Valid range: `1` through `1048576`. |
| `capbox.pool_claims_per_minute` | `120` | restart | Claims per minute one pool serves, whoever claims. Valid range: `1` through `6000`. |
| `capbox.pool_claims_per_ip_per_minute` | `30` | restart | Claims per minute one client address may make across all pools. The address is held in memory only. An IPv4 address counts alone; an IPv6 address counts with the rest of its /64. Behind a reverse proxy, set `api.trust_proxy` so claims are counted per real client; without it every claim shares one address. Valid range: `1` through `6000`. |
| `capbox.pool_owner_max_bytes` | `67108864` (64 MiB) | restart | Bytes one owner's pools hold, items and fallbacks together. A publish or fallback that would pass it is refused whole with `ERR_POOL_FULL`. Lowering it refuses new publishes; stored items stay. Valid range: `1048576` through `1099511627776`. |
| `capbox.pool_max_store_bytes` | `1073741824` (1 GiB) | restart | Bytes all pools on the node hold. A publish or fallback that would pass it is refused whole with `ERR_POOL_STORE_FULL` (HTTP 429). Lowering it refuses new publishes; stored items stay. Valid range: `1048576` through `4398046511104`. |
| `capbox.toll_quote_ttl_seconds` | `300` | restart | Lifetime of a paid-queue quote. Its single-use script is burned, not returned to the pool, when the quote expires. Valid range: `1` through `3600`. |
| `capbox.toll_quotes_per_queue_per_minute` | `60` | restart | Quotes one paid queue may issue per minute. Valid range: `1` through `6000`. |
| `capbox.toll_max_bindings` | `100000` | restart | Quote bindings the node stores at once. Each quote adds one, kept until its expiry plus one quote lifetime, then swept. A quote asked for at the bound answers `429 ERR_RATE_LIMITED` with `Retry-After: 60` and takes nothing from the toll pool. Valid range: `1000` through `10000000`. |
| `capbox.toll_max_bindings_per_owner` | `2000` | restart | Quote bindings one queue owner (the payee, not the sender) may hold at once, out of `capbox.toll_max_bindings`. A quote that would pass it answers the same `429 ERR_RATE_LIMITED` with `Retry-After: 60` and takes nothing from the toll pool, for that owner's queues only; other owners still get quotes. It frees as that owner's bindings are swept, paid or purged. The default is 2% of the default node bound and four times what one fully busy queue holds at the default limits, so ordinary use never meets it and fifty owners are needed to fill the node. A value at or above `capbox.toll_max_bindings` leaves only the node-wide bound. Valid range: `1` through `10000000`. |
| `capbox.toll_quotes_per_ip_per_minute` | `20` | restart | Quotes one client address may request per minute across paid queues. The address is held only in memory and follows the claim limiter's IPv4, IPv6 `/64` and `api.trust_proxy` rules. Valid range: `1` through `6000`. |

See [claim-pools.md](claim-pools.md) for the routes.

Queue sends are stored in the messagebox store, so `messaging.ttl_seconds` and
the node-wide messagebox quotas apply to them as well.

## v3.9.1 feed keys

`[feeds]` configures feeds: one owner posts ciphertext over BRC-31 and members
read it with read secrets of their own, `GET /f/{id}?since=` or the same path as
an event stream, with the secret in the `X-Anvil-Capability` header. Feeds share
the capability box store (`<data_dir>/capbox`). A post is never forwarded to the
mesh, and every bad read gets one fixed 404 `ERR_FEED_REFUSED`. All keys apply
after restart. The per-feed values are the defaults a new feed gets and the
ceilings its owner may lower them to. Lowering a per-feed value applies to
existing feeds too: a feed is held to the lower of what it was created with and
the current setting.

Feeds need `capbox.enabled = true`. With the capability box store off, feeds are
off whatever `feeds.enabled` says, and the node logs one warning at boot.

With feeds off, the retention sweep does not run either: posts that have passed
their age stay stored until feeds are turned back on, and the next sweep then
removes them.

A post is a JSON string, so a client sends ciphertext as base64 or other text.
The node stores it as sent and never reads it.

| Key | Default | Applies | Notes |
|---|---|---|---|
| `feeds.enabled` | `true` | restart | Serves `GET /f/{id}` and the `/feeds/*` owner routes. Off, they answer 404 `ERR_FEEDS_DISABLED`. |
| `feeds.max_feeds_per_owner` | `16` | restart | Feeds one owner may hold. Valid range: `1` through `10000`. |
| `feeds.max_members_per_feed` | `256` | restart | Read secrets one feed may hold. Valid range: `1` through `100000`. |
| `feeds.max_post_bytes` | `65536` | restart | Ciphertext bytes in one post. Valid range: `1` through `262144`. |
| `feeds.max_post_age_seconds` | `604800` (7 days) | restart | How long a feed keeps a post. Valid range: `60` through `31536000`. |
| `feeds.max_posts_per_feed` | `1000` | restart | Posts a feed keeps; the oldest are trimmed first. Valid range: `1` through `1000000`. |
| `feeds.max_bytes_per_feed` | `8388608` (8 MiB) | restart | Ciphertext bytes a feed keeps. Valid range: 1 MiB through 64 GiB, and at least `feeds.max_post_bytes`. |
| `feeds.max_store_bytes` | `1073741824` (1 GiB) | restart | Ciphertext bytes all feeds on the node hold. A post that would pass it is refused with 429 `ERR_FEED_STORE_FULL`. Lowering it refuses new posts and keeps stored ones until retention. Valid range: 1 MiB through 16 TiB. |

Feed owner routes answer these codes. Reads never name a reason: any wrong,
revoked or expired secret, an unknown feed and a suspended feed all get the same
404 `ERR_FEED_REFUSED`. The operator suspends a feed or an owner with
`anvil box suspend`; suspension refuses reads and posts but keeps stored posts.

| Status | Code | Meaning |
|---|---|---|
| 404 | `ERR_FEEDS_DISABLED` | `[feeds] enabled` is off on this node |
| 404 | `ERR_FEED_REFUSED` | the read was refused (fixed answer for every reason) |
| 404 | `ERR_FEED_NOT_FOUND` | owner route: no such feed or member for this identity |
| 400 | `ERR_INVALID_FEED_REQUEST` | malformed request, `since` or `after` |
| 400 | `ERR_INVALID_FEED_OPTION` | a feed option is invalid or out of range |
| 400 | `ERR_INVALID_FEED_POST` | the post is empty or not UTF-8 text |
| 413 | `ERR_FEED_POST_TOO_LARGE` | the post exceeds the feed's size limit |
| 403 | `ERR_OWNER_SUSPENDED` | the operator suspended the feed or identity |
| 429 | `ERR_FEED_LIMIT` | the owner reached `feeds.max_feeds_per_owner` |
| 429 | `ERR_FEED_MEMBER_LIMIT` | the feed reached `feeds.max_members_per_feed` |
| 429 | `ERR_FEED_STORE_FULL` | the node's feeds hold `feeds.max_store_bytes` already |
| 409 | `ERR_OWNER_NOT_HOMED` | creating a feed: the owner's messagebox is homed on another node |
| 429 | `ERR_FEED_ROTATION_LIMIT` | too many rotated-out secrets are still in grace; see `Retry-After` |
| 429 | `ERR_FEED_STREAMS_BUSY` | too many streams are open; see `Retry-After` |

## v3.9.1 push keys

`[push]` configures Web Push: a device of a messagebox owner registers a standard
PushSubscription and is woken with a contentless push when a message arrives. A
push is an empty-body POST (RFC 8030) signed with VAPID (RFC 8292). It carries no
sender, size, scope or content, so there is no payload encryption. All keys apply
after restart.

The owner routes follow the reference message-box server's `POST /registerDevice`
and `GET /devices` (same paths and answer shapes), with two divergences. A web
device sends `platform: "web"` and a `subscription` object (the standard
PushSubscription JSON: `endpoint`, `keys.p256dh`, `keys.auth`) in place of
`fcmToken`, plus exactly one scope: `messageBox` (a box name) or `queue` (the ID
of one of the owner's live capability queues). Any other platform answers
`ERR_PLATFORM_UNSUPPORTED`, with or without an `fcmToken`, since the node holds no
FCM credentials; `platform: "web"` with no `subscription` answers
`ERR_INVALID_DEVICE`. And `POST /unregisterDevice {deviceId}` is added, the owner's
way to delete a subscription and its key. Registering a `deviceId` again
replaces it.

The answer shapes differ from the reference server in two places: `deviceId` is
a string, and `createdAt` and `lastUsed` in `GET /devices` are Unix seconds
(integers), not ISO strings.

The node has a VAPID key of its own, in `<data_dir>/push/vapid.key`, and shows
its public half as `vapid_public_key` under `web_push` in `/.well-known/anvil`. A
browser binds a subscription to the VAPID public key it was made with, so a
subscription made with the node's key can be woken only by this node. To let
several nodes wake one device, the app generates a P-256 key pair, subscribes with
its public key as the `applicationServerKey`, and registers the pair with each
node as `vapid: {privateKey, publicKey}` (raw keys, base64url). The node checks
that the public key derives from the private key and refuses a mismatch. It can't
check the pair against the subscription itself: the PushSubscription JSON doesn't
carry the `applicationServerKey`. The node then signs that subscription's pushes
with the pair. The node stores the keys in the canonical unpadded base64url
form of the parsed bytes, whatever the client sent (a padded or space-wrapped
key is accepted and stored canonical), so `k=` is always canonical. The JWT
`aud` is the endpoint's origin (RFC 6454: lower-case scheme and host, the default
port 443 dropped). `sub` is `mailto:<contact>` when `node.contact` is a bare
email, `node.contact` itself when it is already a `mailto:` or `https:` URI, else
`node.public_url` when that is `https`, else it is left out. Some push services
refuse a push that carries no `sub` (Apple's, for one), so set `node.contact` to
an email address. The private key is stored with the subscription (file mode
0600) and deleted with it. Registering again rotates it. It is never logged,
returned or listed.

`GET /devices` lists the owner's devices: `deviceId`, `platform`, `scope`,
`createdAt`, `lastUsed` and the endpoint's origin. Never the full endpoint, the
subscription keys or a VAPID key. The node does not keep `keys.p256dh` and
`keys.auth`, which a contentless push does not use.

Endpoints must be public `https` URLs: a private, loopback or reserved address,
any scheme but `https` (`http`, `wss` and the rest) or a URL with credentials is
refused at registration, and the send dials only addresses the guard accepts (in
direct and onion modes a name that resolves to a private address is refused at
the dial; in proxy-all mode the proxy resolves the name, not the node, though a
name that can only be local, such as a single label or one ending in `.local` or
`.lan`, is refused before the proxy sees it). Redirects
are not followed. A 404 or 410 from the push service deletes the subscription and
its key; any other failure keeps it.

Push never takes the node down: if the push store or `vapid.key` cannot be
opened or created at start, the node logs one line and runs with push off (the
routes answer `ERR_PUSH_DISABLED`). At start the node deletes `.tmp-*` files left
in `<data_dir>/push/` by a crash, since they can hold an owner key, and skips
(and counts, operator-only) subscription files it cannot parse. At shutdown the
hub stops within 3 seconds: queued pushes not yet started are dropped, in-flight
ones are cancelled, and last-used times not yet written are lost. The push
counters (`push_sent`, `push_failed`, `push_subscriptions_dropped`, `push_shed`,
`push_subscriptions_unreadable`) are operator-only.

| Key | Default | Applies | Notes |
|---|---|---|---|
| `push.enabled` | `true` | restart | Serves `POST /registerDevice`, `POST /unregisterDevice` and `GET /devices`, and sends pushes. Off, the routes answer 404 `ERR_PUSH_DISABLED`. |
| `push.coalesce_seconds` | `30` | restart | A device gets at most one push in any window. The first arrival after a quiet window pushes at once; arrivals after that push share one more push, sent when the window ends, so a device that fetched on the first push still learns of them. A device has at most one push queued or in flight. A device that registers again inside a window (a new endpoint or key for the same scope) gets the push scheduled for that window at its new registration. Valid range: `1` through `86400`. |
| `push.max_devices_per_owner` | `10` | restart | Subscriptions one identity holds. Valid range: `1` through `1000`. |
| `push.max_subscriptions` | `10000` | restart | Subscriptions on the whole node. Valid range: `1` through `10000000`. |

| Status | Code | Meaning |
|---|---|---|
| 404 | `ERR_PUSH_DISABLED` | `[push] enabled` is off on this node |
| 400 | `ERR_PLATFORM_UNSUPPORTED` | the platform is not `web` |
| 400 | `ERR_INVALID_DEVICE` | malformed registration: body, device ID, scope or subscription |
| 400 | `ERR_PUSH_ENDPOINT_REFUSED` | the endpoint is not a public https URL |
| 400 | `ERR_VAPID_KEY_MISMATCH` | the VAPID public key does not derive from the private key |
| 404 | `ERR_DEVICE_NOT_FOUND` | unregister: no such device for this identity |
| 429 | `ERR_DEVICE_LIMIT` | the identity reached `push.max_devices_per_owner` |
| 429 | `ERR_PUSH_STORE_FULL` | the node reached `push.max_subscriptions` |

Registering also answers `ERR_QUEUES_DISABLED`, `ERR_QUEUE_NOT_FOUND`,
`ERR_OWNER_NOT_HOMED` and `ERR_SENDER_CERTIFICATE_REQUIRED` as for queues.

## v3.9.1 earnings and wallet pot keys

A node with a wallet keeps three pots: `default`, which pays for the node's own
actions; `earnings`, which holds what the node was paid for its services; and
`bond`, which holds visible proof of funds. The node's own actions (adverts,
renewals, revocations and `/wallet/send`) spend only `default`, and they fail
rather than touch `earnings` or `bond` when `default` is short. The wallet
scanner sorts coins into the pots at startup and then every 30 minutes.

The scanner never brings back a coin the wallet has spent, even while an
address provider still lists it. This covers a withdrawn earning and a swept
identity coin, including after the spending transaction is mined. It checks
only the wallet's own records, never the network. For each listed coin the
wallet does not already hold, the check makes at most one read of 8 output
rows, one read of 8 sweeps, and one read of 8 stored transactions. The cost
does not grow with the wallet's history. If the check fails for any reason,
the scanner skips that coin and tries again on the next scan.

| Key | Default | Applies | Notes |
|---|---|---|---|
| `payment.legacy_fixed_payee` | `true` | restart | A boolean. On, a direct `X-Bsv-Payment` whose node share pays the node's fixed identity script, rather than the fresh script of the offer, is still accepted, for clients that kept the older fixed payee. The node records the checked payment before it goes to the network, so after a stop and restart the scanner still puts that coin in `earnings`; the record is dropped only when the network conclusively refuses the payment. Off, only the offer's fresh script is accepted and a payment to the fixed script gets a 402. A coin sent to the identity address without the gate pays for no request and is sorted by `wallet.bond_sats`. |
| `wallet.bond_sats` | `0` | restart | How many satoshis of coins received at the node's identity address the scanner keeps in `bond`. An integer, `0` or more; a negative value fails configuration validation. Whole coins only: a coin with no payment record goes to `bond` while the pot holds less than this and the coin fits in what is missing, and otherwise to `default`. `0` keeps no bond. Lowering it does not move coins already in `bond`. The node's own actions never spend `bond`. Needs a node wallet; without one it does nothing. |
| `bond.min_sats` | `0` | restart | The bond this node asks of its peers. An integer, `0` or more; a negative value fails configuration validation. Above `0` it is published in public `GET /status` as `bond.min_sats`; at `0` the field is left out. It is advisory and enforces nothing; refusing peers without a bond is `mesh.min_bond_sats`. Another node's `anvil doctor` and `anvil wallet` read it from at most 16 of that node's configured peers (mesh seeds, class peers given as `key@wss://endpoint`, `peers.seeds` and `overlay.named_peers`), all at once under one 5 second deadline and at most 64 KiB per answer, and show the largest against their own `bond` pot. A peer that answers late, too much or not at all counts as unreachable. |

## v3.9.3 wallet reconciler keys

A node with a wallet runs a reconciler over the wallet's pending transactions
(those sent or waiting to be sent, older than `wallet.reconcile_min_age_secs`).
It starts after the wallet's first scan, then runs every
`wallet.reconcile_interval_secs` and on each new block, and back to back while a
pass is unfinished. For each pending transaction it stores the proof once the
transaction is mined, checked against this node's own headers. It fails a
transaction only on proof that it can never be mined: one of its inputs is spent
on chain by a different transaction with at least
`wallet.reconcile_conflict_depth` confirmations, script-checked, and no source
sees the transaction itself; or it spends an output of a transaction the
reconciler already proved dead. A failed transaction keeps its inputs claimed.
Any fault, disagreement or shallow conflict leaves the transaction unchanged for
the next cycle. Its log line carries counts only. Every key needs a node wallet;
without one they do nothing. `0` means the default; a negative value, or one out
of range, fails configuration validation.

Pacing. A cycle reads at most `wallet.reconcile_batch` pending transactions and
makes at most `wallet.reconcile_lookups` upstream calls, at least one second
apart. The calls are status probes, proof fetches and spend checks against the
public chain services the node is configured with (its ARC broadcaster, block
explorers and proof providers), so they carry the txids and outpoints of the
wallet's pending transactions to those services. Until the wallet is settled,
the next cycle starts two seconds after the last one ends; once it is settled,
or a pass ends with transactions left unsettled, the next cycle waits for
`wallet.reconcile_interval_secs` or a new block. After a failed cycle the wait
starts at 30 seconds and grows to
at most 30 minutes. On a large wallet with many damaged pending transactions,
the first pass can therefore take hours; how long depends on the number of
pending transactions and on how fast the services answer.

Settled. The wallet counts as settled once a pass that started at the first
pending transaction ends having failed no transaction, with every transaction
it examined settled: too young, already final, mined, seen by a source, spent
by itself, waiting on a pending wallet parent, or with every input verified
unspent. A lookup fault, an unreadable stored transaction, a transaction too
wide for `wallet.reconcile_lookups`, a shallow conflict or a status change not
applied keeps it unsettled, so an outage over a whole pass never settles the
wallet. The first pass after a restart resumes where the last process stopped
and is followed by a full one; a pass that leaves more than 4096 transactions
unsettled settles nothing. A transaction left unsettled on three full passes
in a row, spanning at least six hours, is counted as stuck and no longer keeps
the wallet unsettled, unless more than 16 are stuck. An upstream fault counts
toward stuck only when, in that pass, every lookup that faulted for that
transaction (its status probe, the spend check of one of its inputs, the
proof of one conflicting transaction) also gave that same transaction a
usable answer about that same input or conflict: an answer for another
transaction, or about another of its inputs or conflicts, is no evidence for
it, so neither an outage nor a service down for one transaction or one input
marks it stuck. This holds even when the same pass also left the transaction
unsettled for another reason. A transaction with more than 64 such lookups
never becomes stuck on a fault. A transaction with more
inputs than one cycle's lookups can check (`too_wide`) can become stuck; one
that is not wide but meets a budget too small for it (`lookup_short`) never
does, and is tried again next cycle. A stuck transaction is still examined on
every pass, and being stuck never fails it. The same rules hold for the
backfill below, and the wallet is settled only once both passes are.

Dead outputs. Once a transaction is failed as proven dead, its listed outputs
are released from the wallet's funding, so no new action spends change that
can never exist. A bounded, resumable backfill does the same for transactions
failed earlier: it releases outputs only of a transaction it proves dead by the
same rules, never of one that is mined, seen or spent by itself. An output an
action has reserved is skipped and tried again later. Releasing is final: the
wallet does not restore a released output. Right before any write that rests
on a conflict (failing a transaction, writing its dead record or releasing its
outputs), the conflict's block is checked again
against this node's headers, with no network call: it must still be on the
chain at the configured depth. When it is not, that write is not made and the
mismatch is counted `conflict_moved`. The counter counts detected mismatches,
so one transaction can be counted more than once in a cycle (for example by
the fast path and then by the backfill). Such a transaction stays unsettled
and never becomes stuck, since the chain moving or this node's headers lagging
says nothing about the transaction; a later cycle decides again on fresh
evidence. A
transaction failed because a wallet parent died rests on the same conflict:
the parent's dead record carries that conflict's block, which is checked the
same way before the child is failed or its outputs released, and while it
does not hold the child waits, counted `conflict_moved`.

Terminal failed transactions (v3.10.2). A failed transaction the backfill
examines whose every input spends an output of another failed wallet
transaction with no dead record (the long dead chains a damaged wallet
holds) can only change on local evidence. After that examination it is
marked terminal: one entry in the wallet's own key-value table, under a key
an earlier release never reads. Later passes, after a restart too, skip it
without asking any chain service and without taking a place in the cycle's
batch, while the mark holds; each cycle skips at most what a fixed budget of
local reads allows (about a thousand such transactions). A transaction with
more than 32 distinct failed wallet parents is never marked: it is examined
every pass, as before. The mark holds while
every fact its examination read is unchanged, re-read with indexed local
reads: the transaction has no dead record and no proof of its own (no
completed or merkle path on its known row, no proof in the node's proof
store), its inputs spend exactly the parents the mark names, one of its
outputs is still listed or spent by a wallet child, and
each parent it names is still failed with no dead record and was not proven
dead earlier in the same cycle. While the transaction is held as seen, mined
or a malleated twin from an earlier examination, it is examined and counted
by that hold, as before, and its mark is kept. When one of these changes (a parent's root
proven dead, by this release or an earlier one after a rollback; a parent
completed or unfailed by the wallet library; the transaction itself mined),
the mark is dropped and the transaction is examined again by the rules above,
so a chain proven dead later still has its records written and its listed
outputs released. A skipped transaction is counted as its examination counts
it (`backfill_examined`, `failed_unproven`), so no existing count changes
meaning. A mark itself never changes a status, an output, a label or a
balance. Settling changes how often repair looks, and can change when a failed
transaction's verdict is reached: since skips leave room in the batch, a cycle
can go on to further pages and share its spend checks and lookup budget with
them, so a dead attempt can be settled sooner (or later) than without settling,
for example one that would otherwise stay too wide for
`wallet.reconcile_lookups`. Every verdict is the same proof-checked one: a dead
record is written only on a conflict whose proof checks against this node's
headers at `wallet.reconcile_conflict_depth`, with its block checked again
right before the record is written. Its outputs are released one at a time,
and right before and right after each release that same block must still be
the block at its height in this node's headers, at least
`wallet.reconcile_conflict_depth` deep. When it is not, that release loop
releases nothing more of the transaction and the mismatch is counted
`conflict_moved`. A release made before the check that failed stays made;
nothing is undone. The stop is per release loop: if the chain moves back
within the same cycle, a later backfill attempt can release more of the
transaction with a pin that holds again. A call the wallet refuses is not
followed by a pin check, so a transaction can be reported stuck while an
output is still listed (nothing is released). A failed transaction
whose own inputs are verified unspent is not marked, since only a chain
lookup can show a later conflict.

Reorganisations. When this node's headers drop a block, the wallet's proofs in
that block are cleared through the wallet library, and the wallet's completed
transactions that were in it are examined again, by the same rules as pending
ones: a transaction mined again on the new chain gets its new proof; one whose
input is now spent by a conflict at the configured depth on the new chain, or
whose wallet parent is proven dead, is failed by the rules above. Anything
else is left alone, exactly like a pending transaction in the same state: one
a source still sees, one no source sees whose inputs are all unspent, or one
waiting on a wallet parent does not keep the wallet unsettled; an error (a
lookup fault, a stored proof that cannot be used) does. Such a transaction is
examined again on every reorganisation pass (each starts
`wallet.reconcile_interval_secs` after the last one ended) until it is mined
again or proven dead, and costs lookups on each pass until then. Its outputs
stay in the wallet's funding meanwhile: the wallet library does not demote
them. A pass whose transactions change under it by another route ends
unsettled and starts again. A cycle that fails after handling a reorganisation leaves the wallet
unsettled, and the next cycle, after a restart too, examines the dropped
transactions again from the start. A reorganisation whose notice was missed
(the node was down, or the notice was dropped) is caught too: each cycle
checks stored proofs against this node's headers from a saved checkpoint, and
when that checkpoint's block has left the chain, over a window of the larger
of 144 blocks and `wallet.reconcile_conflict_depth` below the checkpoint. A
chain of missed, heavier reorganisations reaching below that window is not
detected; on mainnet that is accepted as practically impossible. The first run
after an upgrade checks every stored proof. A step naming more dropped blocks
than the header store can roll back (144) is refused and counted
(`reorg_refused`): nothing is changed, and the wallet stays unsettled.

Counts. The reconciler's counts carry no txid, amount or address. `backlog` is
the work still to do: pending transactions not yet examined in the running
pass, plus the backfill's failed transactions still to examine.
`backfill_terminal` counts the failed transactions marked terminal over the
backfill's last full pass; `outstanding` and `backfill_outstanding` are
`backlog` and `backfill_backlog` without them: the transactions repair still
has to examine rather than skip. They are estimates and are kept across a
restart, so the first figures after a restart are the real backlog, not every
failed transaction. After a rollback to an earlier release and a
re-upgrade, `backfill_terminal` may read high, and `outstanding` and
`backfill_outstanding` low, until the next full backfill pass ends: records
the earlier release wrote drop marks the count still holds. Each cycle also
counts `backfill_terminal_skipped` (also counted in `backfill_examined` and
`failed_unproven`), `backfill_terminal_marked` and `backfill_terminal_dropped`.
Since a skipped terminal transaction takes no place in the cycle's batch, a
cycle's `backfill_examined` and `failed_unproven` can exceed
`wallet.reconcile_batch`; the transactions examined, not skipped, stay within
it.
`holds_dropped` counts lookup holds the hold table had no room for: their
lookups are asked again sooner, and the fault behind each still keeps its
transaction unsettled. `bad_proof` counts reads of stored proofs that could not
be used, not distinct transactions.
`passes_completed` counts every pending-transaction pass. It starts at 0 when
the node starts, or, after a restart that restores the settled state saved on
disk, at the count that state held, and goes on from there. `repair_passes`
counts the passes completed since the repair last became active (the wallet
went from settled to not settled, for example when a new wallet transaction
arrived) and is 0 while the wallet is settled and not repairing. `anvil doctor`
warns "wallet repair is not finished" only when `repair_passes` has reached 3
and rows are still left: `backlog` above 0, or rows a pass left unsettled,
not counting the stuck ones (they hold nothing back, unless there are more
than 16, and have their own line). A node that has been up for days and
receives a transaction is therefore active for a short while with nothing
left to examine, which doctor reports as running, not as a warning. A repair
that has nothing left to examine but is still not settled after 12 passes (a
normal window after a new transaction takes one or two) warns "wallet repair
has nothing left to examine but has not settled": its settled state may not be
saving ("wallet reconcile settled state was not saved" in the node log), or a
reorganisation check was refused (`reorg_refused`, above).

Re-post. A pending transaction whose inputs are all verified unspent and that
no source has seen is left alone, with one exception: the scanner's sweep of a
coin received at the node's funding address. For each such coin still unspent,
the oldest of its pending sweeps is posted to the network again, as stored:
nothing is created or signed. Each coin is re-posted at most once a day. Right
before the post the coin is checked again, past every cache, and must still be
unspent; the post is skipped while the wallet holds a newer sweep of the same
coin that is younger than `wallet.reconcile_min_age_secs`, whatever its status.
A newer sweep older than that does not hold the post back, pending or not: a
coin left with several stale pending sweeps is exactly what the re-post is
for, and still only its oldest sweep is posted. The post
always goes to the network, even when this process already sent the
transaction, and the day is recorded only once the network has answered. It
needs the ARC broadcaster: with `[arc] enabled = false` nothing is re-posted.

| Key | Default | Applies | Notes |
|---|---|---|---|
| `wallet.reconcile` | `true` | restart | A boolean. Off, the reconciler does not run: the wallet's pending transactions are neither proven nor failed by it. |
| `wallet.reconcile_min_age_secs` | `3600` | restart | Seconds a pending transaction must have existed before the reconciler examines it. From `1` to `2592000`. |
| `wallet.reconcile_conflict_depth` | `6` | restart | The confirmations a conflicting spend of an input needs before the transaction counts as dead. A conflict shallower than this waits. From `6` to `1000`. |
| `wallet.reconcile_batch` | `100` | restart | Pending transactions read per cycle. From `1` to `1000`. |
| `wallet.reconcile_lookups` | `50` | restart | Upstream evidence calls per cycle (status probes, proof fetches and spend checks, including the check of a coin right before its sweep is re-posted), at least one second apart. From `5` to `1000`: 5 is the fewest that let one cycle examine a one-input pending transaction, a funding-address sweep, and a failed transaction whose dead record names a direct conflict. |
| `wallet.reconcile_verdicts` | `200` | restart | Wallet status changes and sweep re-posts per cycle. From `1` to `10000`. |
| `wallet.reconcile_workers` | `4` | restart | Wallet status changes applied in parallel. From `1` to `32`. |
| `wallet.reconcile_interval_secs` | `300` | restart | Seconds between cycles; a new block also starts one. From `60` to `86400`. |

## v3.9.1 owner relay keys

`[relay]` configures the owner relay: `POST /relay/q`, a BRC-31 route. Who may
use it is `relay.allow`: by default only the operator's identity keys
(`api.operator_keys`); `listed` adds the identities in
`relay.allowed_identities`; `open` admits any identity the node admits (the
member-certificate gate and operator suspension apply in every mode; the
identity need not be homed here). The signed JSON body is
`{to, contentType, body, headers}`: `to` is `https://<public host>[:port]/q/<id>`,
`body` is the base64 of the body to post, and `headers` carries the pass-through
headers. The destination sees this node's address and not the client's. Those
inner headers pass through unread; an outer `X-Bsv-Payment` is reserved for the
relay node's own BRC-105 fallback and never enters the envelope. The path
must match exactly, with `<id>` in the queue ID format and no userinfo, query or
fragment. Private, loopback and link-local destinations, plain http and
redirects are refused, and the call goes through the node's proxy mode when one
is set. `headers` admits only `X-Anvil-Capability`, `X-Bsv-Payment`,
`Authorization` when its scheme is `PrivateToken`, and `x-bsv-channel-*` names;
any other name is refused. Values pass to the destination byte for byte,
unread and unlogged; no BRC-31 header leaves. After a relay attempt the answer
is always HTTP 200 with `{status, contentType, body, headers}`: the
destination's status, its `Content-Type`, its body as base64 (at most 64 KiB)
and its `x-bsv-payment-*` and `x-bsv-channel-*` answer headers, as JSON, so a
payment header never reaches the HTTP response of the relay node itself. The
destination and the body are never logged, and the counters
(`relays_sent`, `relays_refused`, operator only) carry no destination.
`relays_refused` counts every refusal or failure after BRC-31 authentication,
including the `relay.allow` refusal; it does not count `ERR_RELAY_DISABLED` or
`ERR_BRC31_REQUIRED`.

Two residuals remain by design. A caller who may relay can tell, by how long the answer takes, a refused or
quickly failed connection from a timed-out one, so any allowed identity can probe which
ports of a public host answer, because every port from 1 through 65535 is
accepted in `to`. In proxy mode the node hands names to the SOCKS proxy
unresolved, so the private-address check is the proxy's, and a proxy on a
private network reaches that network's public-looking names. A name that can
only be local is refused by the node before the proxy sees it: a single label
(`nas`) or a name ending in `.local`, `.localdomain`, `.internal`, `.home.arpa`,
`.lan`, `.home`, `.intranet`, `.corp` or `.private`. With the default
`relay.allow = "operator"` both are confined to the operator; weigh them before
choosing `listed` or `open`.

| Key | Default | Applies | Notes |
|---|---|---|---|
| `relay.enabled` | `true` | restart | Serves `POST /relay/q`. Off, it answers 404 `ERR_RELAY_DISABLED`. |
| `relay.allow` | `operator` | restart | Who may use `POST /relay/q`: `operator` (the identities in `api.operator_keys` only), `listed` (the operator plus `relay.allowed_identities`) or `open` (any identity the node admits). Any other value fails configuration validation. A caller not allowed is refused before any rate token, allowance or in-flight slot is spent. |
| `relay.allowed_identities` | `[]` | restart | A list of 33-byte compressed public keys in hex, used only when `relay.allow = "listed"`; the operator is always allowed. A malformed key fails configuration validation. Set it with `anvil config set` like any key, for example `anvil config set 'relay.allowed_identities=["02..."]'`; the admin settings route takes the same value. |
| `relay.price_sats` | `10` | restart | BRC-105 price for one relay attempt after a free hourly allowance is spent. A paid attempt skips only the free allowances; per-owner rate, in-flight and per-host limits still apply. The node fee is never refunded, including when the destination fails. Valid range: `1` through `100000000`. |
| `relay.max_body_bytes` | `1048576` (1 MiB) | restart | Largest body one relay forwards; the default is the queue send body cap and is also the ceiling. Valid range: `1` through `1048576`. |
| `relay.per_owner_per_minute` | `60` | restart | Relays one identity may make a minute. Valid range: `1` through `6000`. |
| `relay.max_in_flight` | `64` | restart | Relays in flight node-wide. One identity has at most 4 in flight. Over either, the route answers 429 `ERR_RELAY_BUSY` and spends no rate token. Valid range: `1` through `100000`. |
| `relay.free_per_address_per_hour` | `120` | restart | Free relays from one client address in an hour. IPv6 addresses are grouped by /64. Valid range: `1` through `1000000`. |
| `relay.free_per_identity_per_hour` | `120` | restart | Free relays from one identity in an hour. Valid range: `1` through `1000000`. |
| `relay.free_node_per_hour` | `3600` | restart | Free relays for the whole node in an hour, the backstop against rotating identities or addresses. Valid range: `1` through `1000000`. |
| `relay.per_host_per_minute` | `300` | restart | Relays to one destination host and port in a minute. Valid range: `1` through `1000000`. |

Refusals are fixed codes that never echo the destination:

| Status | Code | Meaning |
|---|---|---|
| 401 | `ERR_BRC31_REQUIRED` | the request is not BRC-31 authenticated (not counted) |
| 400 | `ERR_RELAY_DESTINATION_REFUSED` | `to` is missing or not the shape `https://<host>[:port]/q/<id>` with a public host literal |
| 400 | `ERR_RELAY_HEADER_REFUSED` | `headers` names a header the relay does not pass |
| 400 | `ERR_RELAY_BAD_REQUEST` | `contentType` is not a media type or holds a control character, or two `headers` names differ only in case |
| 400 | `ERR_INVALID_RELAY_BODY` | the request body is not the relay JSON or its `body` is not base64 |
| 403 | `ERR_RELAY_NOT_ALLOWED` | `relay.allow` does not admit the identity (the default admits only the operator); counted in `relays_refused` |
| 403 | `ERR_RELAY_NOT_ADMITTED` | the identity does not meet the operator's member-certificate requirement |
| 403 | `ERR_OWNER_SUSPENDED` | the operator suspended the identity |
| 404 | `ERR_RELAY_DISABLED` | `relay.enabled` is off (not counted) |
| 413 | `ERR_RELAY_BODY_TOO_LARGE` | the decoded body exceeds `relay.max_body_bytes` |
| 429 | `ERR_RELAY_BUSY` | the identity has 4 relays in flight, or the node has `relay.max_in_flight`; see `Retry-After` |
| 429 | `ERR_RELAY_RATE_LIMITED` | the identity reached `relay.per_owner_per_minute`; see `Retry-After` |
| 429 | `ERR_RELAY_HOST_BUSY` | the destination host and port reached `relay.per_host_per_minute`; see `Retry-After` |
| 402 | `ERR_PAYMENT_REQUIRED` | a free hourly address, identity or node allowance is spent; the BRC-105 headers offer one attempt for `relay.price_sats` |
| 429 | `ERR_RELAY_ALLOWANCE_SPENT` | a free hourly allowance is spent but the node cannot offer payment at the relay price; see `Retry-After` |
| 503 | `ERR_RELAY_PAYMENT_UNAVAILABLE` | a paid relay request reached a node whose relay and payment-gate prices are inconsistent |
| 502 | `ERR_RELAY_REDIRECT` | the destination answered with a redirect, which is not followed |
| 502 | `ERR_RELAY_RESPONSE_TOO_LARGE` | the destination's answer body exceeds 64 KiB or its passed-through answer headers exceed 8 KiB |
| 502 | `ERR_RELAY_UNREACHABLE` | any other failure once `to` parsed: a name that does not resolve or resolves to a private address, a refused or timed-out connection, a TLS failure, a 1xx answer, a read error or the relay's 30 second deadline |

A request refused before the rate token is taken (request validation 400s,
401, 403, 404, 413 and the busy 429) costs no token. A BRC-105 payment refusal
happens after that admission and does cost one per-owner rate token. The checks run in this order: BRC-31,
`relay.allow`, admission, the whole request (`to`, `contentType`, `headers`, size), an
in-flight slot, the rate token, the destination host limit, the free hourly
allowances, then the call. A paid retry runs the same checks except the free
allowances. The payment is durably accepted before the call and buys that one
attempt, so destination failure does not refund it.

## v3.9.1 OHTTP gateway keys

`[ohttp]` controls the RFC 9458 gateway at
`/.well-known/ohttp-gateway`. `GET` returns the current public configuration as
`application/ohttp-keys`; `POST` accepts `message/ohttp-req` and returns
`message/ohttp-res`. The decrypted Binary HTTP request runs through the normal
route chain in-process with no originating client address. It may target only
this node, cannot target the gateway recursively, and cannot stream. The
gateway buffers the response under the configured cap.

The private key directory is generated with mode `0700` under
`<data_dir>/ohttp`, and its key file has mode `0600`.
`sudo anvil ohttp rotate` rotates it through the operator API. `sudo anvil ohttp status`
shows only key IDs and the previous key's grace end; no route or command
returns private key material. The gateway has no replay store: the normal
payment verifier rejects a replayed payment, while an unpaid queue send can be
delivered more than once.

| Key | Default | Applies | Notes |
|---|---|---|---|
| `ohttp.enabled` | `true` | restart | Serves key discovery and encapsulated requests. Off, both methods answer 404 `ERR_OHTTP_DISABLED`. |
| `ohttp.per_minute` | `600` | restart | Node-wide OHTTP request bucket. Valid range: `1` through `60000`. |
| `ohttp.max_request_bytes` | `10502144` | restart | Outer encrypted request cap: the 10 MiB largest JSON route bound plus 16 KiB. Valid range: `1024` through `67108864`. |
| `ohttp.max_response_bytes` | `1048576` | restart | Largest buffered inner response. Valid range: `1024` through `67108864`. |
| `ohttp.max_in_flight` | `64` | restart | Inner handlers allowed to remain in flight node-wide, including handlers that outlive the gateway deadline. Valid range: `1` through `4096`. |
| `ohttp.shared_limit_factor` | `10` | restart | Multiplier for the shared per-address allowance charged by all OHTTP inner traffic. Valid range: `1` through `100`. |
| `ohttp.key_grace_minutes` | `1440` | restart | Time the previous configuration keeps decrypting after rotation. Valid range: `1` through `525600`. |

An OHTTP relay appears to the node as one outer address, and the inner
requests it forwards carry no client address. The per-address limits therefore
count all of a relay's users together, under one shared allowance that is
`ohttp.shared_limit_factor` times one client's; raise the factor if a relay
serves many users.

The outer body is read under the same memory admission as the node's other
public body routes, so a busy node answers 503 `ERR_OHTTP_BUSY` with
`Retry-After`, and a body that arrives too slowly answers 408
`ERR_OHTTP_REQUEST_TIMEOUT`. If the key directory cannot be created or the
first key cannot be written, the node starts with the gateway off and logs
`OHTTP gateway disabled: key storage is unavailable`.

Outer failures have fixed responses and never echo encrypted input. Inner
policy errors are encrypted in the OHTTP response.

| Status | Code | Meaning |
|---|---|---|
| 404 | `ERR_OHTTP_DISABLED` | the gateway is off |
| 415 | `ERR_OHTTP_CONTENT_TYPE` | the outer media type is not exactly `message/ohttp-req` |
| 413 | `ERR_OHTTP_REQUEST_TOO_LARGE` | the outer body exceeds `ohttp.max_request_bytes` |
| 429 | `ERR_OHTTP_RATE_LIMITED` | the node-wide bucket is empty |
| 422 | `https://iana.org/assignments/http-problem-types#ohttp-key` | the key ID is not current or in its grace window; refetch the key configuration |
| 400 | `ERR_OHTTP_DECRYPT_FAILED` | the encrypted request is malformed or cannot be decrypted |
| 400 | `ERR_OHTTP_INVALID_REQUEST` | the decrypted bytes are not a valid Binary HTTP request |
| 400 | `ERR_OHTTP_TARGET_REFUSED` | the encrypted target is another host or the gateway itself |
| 400 | `ERR_OHTTP_STREAM_REFUSED` | the request asks for SSE, or the handler streams or flushes |
| 503 | `ERR_OHTTP_BUSY` | all `ohttp.max_in_flight` inner-handler slots are occupied, or the node's body memory admission has no room for the outer body |
| 408 | `ERR_OHTTP_REQUEST_TIMEOUT` | the outer body did not arrive in time |
| 502 | `ERR_OHTTP_RESPONSE_TOO_LARGE` | the inner response exceeds `ohttp.max_response_bytes` |
| 504 | `ERR_OHTTP_DEADLINE` | the inner handler did not finish before the fixed gateway deadline |
| 500 | `ERR_OHTTP_INNER_FAILED` | the inner handler failed |
| 500 | `ERR_OHTTP_RESPONSE_FAILED` | the encrypted response could not be constructed |
| 500 | `ERR_OHTTP_ROTATION_FAILED` | the operator-triggered key rotation could not be persisted |

## v3.9.1 payment-channel keys

`[channels]` controls the one-way payment-channel core: the terms, open, fund,
refund-reissue, status and close messages, channel updates as a payment method
on every route the node prices for itself, the close scheduler that settles
each channel before its refund lock, and the operator's `anvil channels` view.
The feature stays off by default in v3.9.1: payment channels have not yet run
on a BSV network, so each operator opts in with `channels.enabled = true`.
Records are durably stored under `<data_dir>/channels/`. All keys apply after
restart and work through install `--set`, `anvil config set`, and the settings
API.

| Key | Default | Applies | Notes |
|---|---|---|---|
| `channels.enabled` | `false` | restart | Serves the `bsv-channel/v1` routes, offers channel updates on priced routes, runs the close scheduler and lists the method in x402 discovery. Off by default for v3.9.1 (opt in). |
| `channels.close_margin_blocks` | `144` | restart | Blocks before the refund lock at which the node closes a channel with an accepted update (close due at `L - close_margin_blocks`). Must be at least 1. |
| `channels.default_lock_blocks` | `1008` | restart | Suggested lock duration. Must be at least `2 * close_margin_blocks + 6` and no greater than `max_lock_blocks`. |
| `channels.max_lock_blocks` | `8640` | restart | Greatest accepted lock duration; must be below 500,000,000. |
| `channels.min_fee_sats` | `100` | restart | Minimum fixed miner fee committed by every refund and split; valid range: 1 through 2,099,999,999,999,999 satoshis. |
| `channels.min_output_sats` | `1` | restart | Minimum non-zero node or payer split output. The fee plus this value must not exceed 2,100,000,000,000,000 satoshis; zero payer change remains valid. |
| `channels.max_pending_per_payer` | `4` | restart | Greatest number of opened or awaiting-confirmation channels for one authenticated payer; from 1 through `max_pending`. |
| `channels.max_pending` | `1000` | restart | Node-wide opened or awaiting-confirmation limit; from 1 through `max_channels`. |
| `channels.max_channels` | `10000` | restart | Node-wide limit on stored channel records of every state (closed ones until they retire, and write-uncertain ids); must be at least 1. |
| `channels.open_expiry_seconds` | `3600` | restart | Deletes an unfunded open after this many seconds; must be at least 1. |
| `channels.max_beef_bytes` | `1048576` | restart | Maximum decoded Atomic BEEF size for fund, proof and reissue bodies; 1 through 16,777,216 bytes. The authenticated request body is bounded before buffering. |
| `channels.stale_tip_minutes` | `90` | restart | A paid channel update is refused with `temporarily-unavailable` once the node's header tip is older than this many minutes, so the payer pays another way; the close scheduler never waits on the tip and closes against a height estimated from the tip header's age. 1 through 10,080. Doctor row `channels.stale_tip`. |
| `channels.terminal_keep_blocks` | `144` | restart | A closed channel record (its node output in the earnings pot, or a return) is deleted from disk and memory this many blocks after its close confirmed. Until then it counts against `max_channels`. A record still owing its earnings insertion, or whose last write is uncertain, is never deleted. 1 through 10,000,000. Doctor row `channels.terminal`. |

## v3.9.1 storage keys

`[storage]` rents out disk to hold files for anyone who uploads them. Each file
is kept until its retention ends, then deleted. Files are stored by content
under `<data_dir>/storage/`, served at `/cdn/{objectID}` by a random object ID,
and nothing about them crosses the mesh. All keys except `storage.draining`
apply after restart.

The guided install asks "Rent out storage on this server? Files are kept until
they expire, then deleted." and, on yes, "How much disk may storage use? This
server has <free> free. Suggested: <half>." An unattended install, or one whose
`--set` names a storage key, asks nothing.

A `storage.max_bytes` over the data dir's free disk plus the bytes already
stored is refused while storage is on: at install, by `anvil deploy --set`, by
`anvil config set` and by `PATCH /admin/settings`. Lowering the cap refuses new
uploads and never deletes a file before it expires. Stored files and open
reservations together never pass the cap, and at or under the floor
(`storage.min_free_bytes`) every upload is refused whatever the cap says.
Storage also requires `node.public_url` to be a public HTTPS base URL and a
funded node wallet. Every initial advert and every renewal spends a 1-satoshi
output plus its mining fee. New settings writes refuse to enable storage until
the HTTPS URL is present; a legacy enabled configuration still boots, but
uploads stay unavailable and `anvil doctor` warns.

| Key | Default | Applies | Notes |
|---|---|---|---|
| `storage.enabled` | `false` | restart | Serves `POST /quote`, `POST /upload`, `PUT /put`, `GET /find`, `GET /list`, `POST /renew` and `GET /cdn/{objectID}`. Off, they answer `ERR_STORAGE_DISABLED`; unexpired files keep the node draining so their reads continue. |
| `storage.draining` | `false` | now | Refuses new files and renewals with `ERR_STORAGE_DRAINING` while continuing reads for files already paid for. |
| `storage.allow` | `"open"` | restart | `open` admits any BRC-31 identity, `operator` admits the operator, and `listed` admits the operator and the configured identities. |
| `storage.allowed_identities` | `[]` | restart | Compressed 33-byte public keys in hex for `listed` mode. |
| `storage.max_bytes` | `0` | restart | Bytes stored files and open reservations may hold together. Required (above `0`) when storage is enabled. Valid range: `0` through `1125899906842624` (1 PiB), and at most free disk plus stored bytes while enabled. |
| `storage.min_free_bytes` | `5368709120` (5 GiB) | restart | The floor: free bytes the data dir's disk keeps. At or under it every upload is refused. Valid range: `0` through 1 PiB. |
| `storage.max_object_bytes` | `1073741824` (1 GiB) | restart | Bytes in one file. Valid range: `1` through 1 PiB. |
| `storage.min_retention_minutes` | `60` | restart | Shortest retention an upload may ask for. Valid range: `1` through `5256000` (ten years), and at most `storage.max_retention_minutes`. |
| `storage.max_retention_minutes` | `525600` (one year) | restart | Longest retention an upload may ask for. Valid range: `1` through `5256000`. |
| `storage.upload_window_minutes` | `60` | restart | Minutes an issued `/put` URL holds its in-memory space reservation. Valid range: `1` through `5256000`; reservations never survive restart. |
| `storage.price_per_gb_month_sats` | `100000` | restart | Customer price for `/upload` and `/renew`, the price `POST /quote` answers: satoshis per gigabyte (10^9 bytes) per 30-day month (43200 minutes), rounded up, and never under the advert floor (the advert transaction's mining fee at the wallet's default rate plus its 1-satoshi output). The default is the reference storage server's 0.03 USD at its 30 USD/BSV fallback rate. `0` is the operator's explicit subsidy: admitted callers upload and renew free, the node pays every advert, and `anvil doctor` notes it as `storage.price_zero`. The operator is never charged. Valid range: `0` through `2100000000000000`. |

To stop selling without stranding a paid file, first set
`storage.draining = true` and leave the daemon running through the upload
window (60 minutes by default). Only then change restart-applied storage
settings or restart the node; restart drops unused in-memory upload
reservations.

While storage is on and priced above `0`, the storage price floor (the advert
floor above) replaces any `api.endpoint_prices` entry for `/upload` and
`/renew`: those routes charge each request's size times retention, never the
configured endpoint price. `/.well-known/x402` lists both with the floor as
the price and two catalog fields: `price_varies: true` (the price a request
pays can differ from the listed one) and `price_is_minimum: true` (the listed
price is the least a request costs, and `POST /quote` answers the exact one).
At a price of `0` neither route is listed.

`sudo anvil storage status` reads `GET /admin/storage`: enabled, `max_bytes`,
used, reserved, free disk, the floor, the largest file, the retention bounds,
the file count and pending advert count. `sudo anvil storage files` reads `GET /admin/storage/files`,
every stored file with its uploader, size, type and expiry. `anvil doctor`
warns with `storage.cap_exceeds_disk` when the cap is more than the disk can
hold, and with `storage.floor_reached` when free disk less open reservations is
at or under the floor. It warns with `storage.public_url_missing` when enabled
storage lacks its public HTTPS host.

## Custom capabilities

Use an array of tables for each custom capability:

```toml
[[capabilities.custom]]
type = "terms"
url = "https://example.invalid/terms"
```

`PATCH /admin/settings` replaces the whole `capabilities.custom` list, so send
every entry to retain. The change takes effect after restart.

`sudo anvil storage put <file> --retention <minutes>` hashes the file, asks
`POST /admin/storage/upload` for an authorized URL, and streams the bytes to
`PUT /put`. The node refuses the upload if the streamed SHA-256 differs.

`sudo anvil storage delete <objectID|uhrp URL>` durably hides a stored object,
spends its availability advert without a successor, and then removes its
bytes. An interrupted takedown resumes after restart. `storage block <sha256>`
and `storage unblock <sha256>` maintain the private-mode hash blocklist in the
data directory; `storage blocklist` prints it. Add `--delete` to block and take
down every stored object with that hash.

`sudo anvil storage pull <https URL> --sha256 <hex> --retention <minutes>`
fetches through the public-address-only network path. Pulls require HTTPS,
refuse redirects and private destinations, reserve capacity before reading the
response body, enforce `storage.max_object_bytes`, and commit only when the
streamed hash matches. A successful pull uses the same advert path as upload.

Storage routes answer errors as `{"status":"error","code","description"}`:

| Status | Code | Meaning |
|---|---|---|
| 200 (`/quote`), 404 (other routes) | `ERR_STORAGE_DISABLED` | `[storage] enabled` is off on this node |
| 200 (`/quote`), 403 (new work routes) | `ERR_STORAGE_DRAINING` | storage is draining; paid reads and reserved `PUT /put` continue |
| 400 | `ERR_NO_SIZE` | `/quote`: no `fileSize` |
| 400 | `ERR_NO_RETENTION_PERIOD` | `/quote`: no `retentionPeriod` |
| 400 | `ERR_INVALID_SIZE` | `/quote`: `fileSize` is not a positive whole number, or is over `storage.max_object_bytes` |
| 400 | `ERR_INVALID_RETENTION_PERIOD` | `/quote`: `retentionPeriod` is outside the retention bounds |
| 507 | `ERR_STORAGE_FULL` | `/quote`: the file does not fit under the cap or above the floor now |
| 401 | `ERR_BRC31_REQUIRED` | `/find` and `/list` need BRC-31 authentication |
| 400 | `ERR_NO_UHRP_URL` | `/find`: no `uhrpUrl` |
| 404 | `ERR_NOT_FOUND` | `/find`: no live file with that UHRP URL for this caller; `/cdn`: no such object |
| 500 | `ERR_FIND` | `/find` failed inside the node |
| 500 | `ERR_LIST` | `/list` or `/admin/storage/files` failed inside the node |
| 500 | `ERR_INTERNAL` | `/quote` or `/cdn` failed inside the node |
| 403 | `ERR_STORAGE_NOT_ALLOWED` | `/upload` or `/renew`: the identity is outside the storage access policy |
| 402 | `ERR_PAYMENT_REQUIRED` | `/upload` or `/renew`: the price (`storage.price_per_gb_month_sats`, as `POST /quote` answers it) is not paid yet; the answer carries the BRC-105 challenge and the node's other payment offers. Never sent to the operator, or at a price of `0` |
| 400 | `ERR_PAYMENT_FAILED` | `/upload` or `/renew`: the payment does not cover the price or the node wallet refused it; nothing was reserved or spent |
| 503 | `ERR_STORAGE_PAYMENT_UNAVAILABLE` | `/upload` or `/renew` is priced but the node cannot take payment (no payee: `identity.wif` or the wallet missing) |
| 400 | `ERR_INVALID_HASH` | missing or invalid required admin SHA-256, or an invalid optional customer SHA-256 pin |
| 400 | `ERR_INVALID_UPLOAD_METADATA` | `/put` metadata is malformed or differs from its reservation |
| 400 | `ERR_INVALID_OBJECT_ID` | `/put` object ID is not canonical |
| 401 | `ERR_INVALID_HMAC` | `/put` authorization does not verify |
| 409 | `ERR_UPLOAD_IN_PROGRESS` | another request is writing this reservation |
| 410 | `ERR_UPLOAD_EXPIRED` | the `/put` reservation is missing or past its deadline |
| 400 | `ERR_SIZE_MISMATCH` | the upload body length differs from the reserved size |
| 400 | `ERR_HASH_MISMATCH` | the upload body differs from its declared SHA-256 |
| 403 | `ERR_HASH_BLOCKED` | `/put`, operator upload, or pull encountered an operator-blocked SHA-256 |
| 400 or 502 | `ERR_PULL_SOURCE` | the pull source is invalid, non-public (including a name that can only be local: a single label, or one ending in `.local`, `.localdomain`, `.internal`, `.home.arpa`, `.lan`, `.home`, `.intranet`, `.corp` or `.private`), redirects, cannot be reached, or does not answer directly with content |
| 400 | `ERR_MISSING_FIELDS` | `/renew` omitted `uhrpUrl` or `additionalMinutes` |
| 400 | `ERR_INVALID_TIME` | `/renew` received an invalid extension |
| 404 | `ERR_OLD_ADVERTISEMENT_NOT_FOUND` | `/renew` cannot find the current advert output |
| 409 | `ERR_RENEWAL_NEEDS_LISTING` | `/renew` on a node that does not list, of a file with advert state from when it listed; refused before any charge, and renewable again once the node lists |
| 500 | `ERR_INTERNAL_UPLOAD` | upload URL creation failed inside the node |
| 500 | `ERR_INTERNAL_RENEW` | renewal failed inside the node |

### Base edits

Pass `--base` to edit the root-owned TOML:

```text
sudo anvil config set --base node.name=relay-1
sudo anvil config unset --base node.contact
```

Base edits require root. If the overlay already sets that key, the edit is
refused with `set in the overlay; unset it there first` so the requested change
cannot be hidden by precedence.

Filesystem paths, listen addresses, TLS material, `node.mode`,
`node.data_dir`, and identity settings are root-only and cannot be placed in
the overlay, including through a containing inline table or array of tables.
Edit root-only settings with `--base` or by hand, except `node.data_dir`: it is
tied to the service unit and can only be chosen at installation with
`anvil deploy --set node.data_dir=...`.

For unusual TOML formatting, edit by hand. The text editor intentionally
refuses multi-line values and existing `[[array-of-tables]]` sections. Ordinary
single-line edits retain surrounding comments.

## Advertisement upkeep

Each cycle the node revokes its own stale adverts and its surplus duplicates.
A stale advert is one for a name the node no longer hosts (or, with
`overlay.publish_topics`, no longer lists). A surplus duplicate is an older
advert for a name the node does host. The newest is kept. "Newest" means newest
stored on this node, not newest on chain.

- With `overlay.publish_topics`, the node builds at most one revoke transaction
  per protocol per cycle, so up to two.
- On the default path, the node builds the engine's one revoke transaction and
  at most one more for surplus duplicates, so up to two.
- When the advert mint limit has tripped, the default path skips its revokes
  for that cycle too.
- An advert whose stored record has no transaction (BEEF) cannot be spent by
  the node. It may still be live on chain. The node skips it, logs it each
  cycle, and never cleans it up.
- A topic whose declaration is refused at boot is not hosted, so its advert is
  revoked. After you fix the declaration, restart the node. The advert is
  minted again after the restart.
- Never run two boxes with the same identity key at the same time. They share
  wallet keys, and each would revoke the other's adverts, even with the same
  topic set.
- Adverts published under an old `node.public_url` or an old identity key are
  not revoked. They belong to a different name and are left alone.

## Installation

`anvil deploy --set section.key=value` may be repeated. The settings are
applied to the rendered base before preflight and service-unit rendering, and
the result is validated before it is written. An assigned `node.data_dir`
therefore controls directory preparation and the unit's `ReadWritePaths`.
`ANVIL_SET` provides the same assignments separated by newlines; explicit
`--set` flags are applied afterward.

Deployment never overwrites an installed node config. When it finds one, it
prints `already installed; use sudo anvil config set` and leaves that config
unchanged.
