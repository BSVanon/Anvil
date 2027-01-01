# Operator Guide — Gateway Mode

This covers how `[gateway]` routes a request between this node's own API and a publisher's
own domain, how `api_host` is resolved and validated, and the fixed rate limits gateway mode
applies. It does not cover the sites file's format or the CLI that manages it — see the
`anvil gateway sites --help` command for those operations.

## Holding a site version

An operator can locally hold one explicitly configured site at a tracked version:
`anvil gateway site pin ENTRY --seq N` or `anvil gateway site pin ENTRY --outpoint TXID_VOUT`.
Use `anvil gateway site unpin ENTRY` to resume the latest version. Pins are written to the
data-directory sites overlay and take effect through hot reload; they do not remove the site.

The gateway returns `503 pinned version unavailable` when the selected version is unknown,
pending, reorged away, or cannot be proven in that origin's tracked history. It never serves
the latest version instead. Root requests and `?seq=-1` use the pin, while an explicit sequence
still requests that history entry. A DNS TXT record only identifies an origin: TXT cannot set a
pin. Add a TXT-discovered domain explicitly before pinning it.

A sites file or overlay with a malformed line, including a malformed pin, is refused as a whole
with `reason=ERR_GATEWAY_SITE_INVALID` in the node's log. The `source` field identifies the
affected sites input, and the gateway keeps serving its last good sites list.

A pin governs what this node serves from the moment the node loads it. A shared cache may still
serve the previous root response until that response's `max-age` expires. Content already fetched
by outpoint is immutable and stays cached wherever it was cached; a local pin cannot recall an
answer that another cache already holds.

For a domain entry, the site host follows the domain's current DNS answer immediately, including
its pin and any stale-grace fallback. Node-wide current-version reads and scoped content move to
the new mapping on the follower's next live refresh.

## Install

For a new gateway install, pass the API host, ACME account email, and explicit
terms consent to the installer in one command:

```bash
curl -fsSL https://raw.githubusercontent.com/BSVanon/Anvil/v3.10.3/scripts/install.sh | sudo env ANVIL_MODE=gateway ANVIL_API_HOST=gateway.example.org ANVIL_ACME_ACCEPT_TOS=true ANVIL_ACME_EMAIL=ops@example.org bash
```

`ANVIL_ACME_ACCEPT_TOS` accepts `true` or `false`; `true` records consent in
the new gateway config. Omit it to leave certificate issuance disabled. These
values only affect a new config, so an upgrade leaves existing ACME and
messaging settings unchanged.

The gateway installer skips the funding screen and prints a pointer to
`anvil info` for the node's funding address. Tip updates use the free path.
A gateway with storage enabled pays for every storage advert and renewal
from the node wallet, including when `storage.allow = "operator"` or storage
writes are subsidized.

For a fully unattended run (no terminal — cron, cloud-init, a provisioning
tool), add `ANVIL_UNATTENDED=1` to the command above. The identity-backup
screen is skipped and the private key is never printed; back it up from the
printed `.env` path yourself. See [the Install section of README.md](../../README.md#unattended-install)
for the full variable list.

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

## IP-only gateway

An IP-only gateway serves its API and authenticated `/mesh` over HTTPS on its
own public IP addresses. It can run without a domain name. Use the release
installer from the preceding section as `<install-url>`.

```bash
curl -fsSL <install-url> | sudo env ANVIL_MODE=gateway ANVIL_UNATTENDED=1 \
  ANVIL_API_IPS=auto bash -s -- --set gateway.ip_tls=acme --set gateway.acme_accept_tos=true
```

`ANVIL_API_IPS=auto` reads the server's interfaces and keeps public IPv4
and stable public IPv6 addresses. On a NAT-only server, it reports the
following error.

```text
no public address on this machine's interfaces (NAT?) — set ANVIL_API_IPS to the server's public IP(s)
```

You can supply a comma-separated list of up to four public IPv4 or IPv6
literals instead. Ports 80 (ACME HTTP-01 validation) and 443 (HTTPS) must
be reachable on every listed IP.

`gateway.ip_tls = "acme"` enables IP certificate issuance. Set
`gateway.ip_acme_directory` to choose the CA directory. The default is
Let's Encrypt production, and staging uses
`https://acme-staging-v02.api.letsencrypt.org/directory`.
`gateway.ip_acme_profile` defaults to `shortlived`, with a certificate lifetime
of about 160 hours.

On first start, Anvil requests one certificate per IP and stores the
certificates and a dedicated ACME account under `<data_dir>/acme-ip`. It
renews each certificate when half its lifetime is left. After a failure it
retries in 10 minutes, doubling the delay up to 6 hours, and continues to
serve the current certificate until it expires. Changing
`gateway.ip_acme_directory`, for example from staging to production, orders a
new certificate for each IP at the next start, and the old one is served until
the new one arrives. A certificate that was issued but could not be written
to disk is served from memory while Anvil retries the write; no new order runs
before that certificate's normal renewal time. Keep the data directory
across restarts and reinstalls. Let's Encrypt allows five certificates for
the same IP in seven days, so repeatedly wiping the directory can exhaust
that limit.

`anvil doctor` reports `gateway.api_ips` and checks `gateway.ip_cert` for
each IP. The certificate check fails if the terms are unaccepted or the
certificate is missing or expired. It warns when less than 48 hours remain
or the last renewal failed.

Use `pubkey@ws://<IP>:8333@https://<IP>` for an IPv4 mesh peer and
`pubkey@ws://[<v6>]:8333@https://[<v6>]` for an IPv6 mesh peer.

Operators can also add a named `gateway.api_host` or sites. Named hosts keep
using autocert. Content served directly on the gateway's IP hosts runs in a
[browser sandbox](content-serving.md#content-on-gateway-ip-hosts).

## Routing order

The gateway routes HTTPS requests by their Host header. It lower-cases the host,
strips any `:port` and removes one trailing dot, so `Admin.Example.ORG`,
`admin.example.org:9333` and `admin.example.org.` all compare equal.

1. **The path is exactly `/mesh` and the request meets the mesh admission rules.**
   IP admission requires TLS with empty SNI and a Host matching an entry in
   `api_ips`. Named admission requires the normalised Host and SNI to match
   `api_host`. The mesh handler accepts HTTP/1.x.
2. **The Host is an API host, loopback host or isolated content host.** The
   request reaches the API if its Host matches `api_host` or an entry in `api_ips`,
   or is a loopback host. Loopback hosts include `localhost`, IPv4 literals anywhere in
   `127.0.0.0/8`, and `::1` with optional brackets and port. A request for
   a valid label under `content.isolated_host` goes to the API's isolation
   handler before site lookup.
3. **Otherwise, if the Host is an allowed site** (an entry in the sites file, or an origin the
   Host's `_ordfs` TXT record names), the request reaches that site's content.
4. **Anything else** gets a plain 404.

The loopback rule exists so the local CLI and `anvil doctor` keep working on a gateway node —
they reach the API at `http://127.0.0.1:9333` and `http://localhost:9333` regardless of what
public API hosts are configured.

With `api_host` empty, the API is reachable on loopback, the explicitly listed
`api_ips`, and valid label hosts when `content.isolated_host` is configured.

## `api_host`: default and failure rules

`api_host` is resolved once, when the config is loaded:

- **If unset,** it defaults to the DNS host of `[node] public_url`. Overlay federation calls this
  node at `public_url`, so leaving `api_host` unset on a node that already sets `public_url`
  (the common case for a node turning gateway mode on) gets a working, consistent value for
  free.
- **If `[gateway] enabled` is true,** config loading requires a resolved
  `api_host` or at least one entry in `api_ips`. When `api_ips` is set, an
  IP-based `public_url` must use `https://`, list its address in `api_ips`, and
  enclose an IPv6 address in brackets. Without `api_ips`, an IP-based
  `public_url` loads as in earlier releases: its address becomes `api_host`.
- **A configured API IP cannot also appear in `api_host` or the sites file.**
- **If both `api_host` and a named `public_url` are explicitly set and their hosts disagree,**
  config loading also fails. Overlay federation calls this node at `public_url`; if Router is
  actually keyed off a different `api_host`, federation traffic arriving at `public_url`'s
  host would 404 instead of reaching the API.
- **`api_host` must not also be listed in the sites file.** If the sites file has a `domain`
  entry equal to `api_host`, config loading fails outright — the API always wins over a site
  at the same name (Router checks `api_host` first, unconditionally), so listing it as a site
  too is a misconfiguration, not a harmless no-op. If a sites-file edit introduces this
  overlap on a running node (picked up by the hot-reload ticker rather than at config load),
  the conflicting entry is instead dropped from that reload's snapshot, with one warning
  logged — the node keeps running on its last-good routing rather than failing a restart it
  never had to do.

## Certificate registrations

`[gateway] allow_registration = true` mounts the certificate-gated
`POST /gateway/sites` and `DELETE /gateway/sites/{domain}` routes. It requires
`[gateway] enabled = true` and a valid `[certgate]` section. The daemon writes
these entries to `<data_dir>/gateway-registrations.conf`, using the same lock
and atomic replacement as the operator sites file. It never writes the
operator file. The live allowlist merges both files; a missing registrations
file is empty, and a parse error keeps the last good merged snapshot.

Operator-file domains cannot be changed through the API. Registrations are
owned by the authenticated identity, capped at 10 per identity and 1,000 in
total, and removed for that identity on certificate revocation. Registration
does not choose content: the domain's `_ordfs` TXT record remains authoritative.
A registration request that races certificate revocation is refused with `403 ERR_CERTIFICATE_REQUIRED`.

This switch shares one BRC-31 handshake with the messagebox routes. Enabling it,
or `[messaging] require_sender_certificate`, requests a certificate from every
BRC-31 client. A client without one cannot authenticate to message reads or any
other BRC-31 route on the host.

## Versioned content

Gateway content uses the same ORDFS-compatible version tracker as the node API.
A site may request `/content/<origin>?seq=N` or the `:N` path form. Sequence 0
is the tracked origin and every spend advances the sequence, including a plain
transfer without a new inscription. Responses carry `X-Ord-Seq`. An explicit
sequence becomes `immutable` only after the resolved location has at least six
confirmations; this confirmation rule is Anvil's documented divergence from
ORDFS. See [Proof and Content Endpoints](../API_REFERENCE.md#proof-and-content-endpoints)
for the complete cache and numbering contract.
When enforcing its content-scope limits, the gateway scans the origin and latest-version trees before older-version roots.

`[content] serve` governs only the API's `/content` routes, never a site host: each site
keeps its `content_scope` in every mode, `"off"` included. On a `"scoped"` gateway the API
host serves the sites' scope as well. See [Which Content the API Serves](content-serving.md).

### Watch a site version

Configure an origin in [`ops.watch_sites`](settings.md#v3110-site-watch-settings)
to watch for changes to a site's content. Run `anvil watch status` for one
line per site or `anvil watch status --json` for the operator API response.
After reviewing the latest version, run `anvil watch ack <name> <outpoint>`
with the site's name and latest content outpoint.

The status code matches the operator doctor's `watch.site_version` row.
An empty code means there is no additional condition. `not_tracked` means
the tracker has no observation for the origin, and `tracker_error` means
the read failed. `alert_undelivered` means the warning remains active
because the webhook has yet to deliver it. `state_unwritten` means the
version change could not be saved. `delivery_unwritten` means the webhook
received the alert but its receipt could not be saved. `state_unsure` means
the state file was replaced and its directory sync did not confirm durability.

If every write to the data directory fails and the node restarts after
observing a new version but before delivering its warning, that one pending
warning can be lost.

## Site maps (ORDFS-compatible)

When a site's pin-aware latest inscription has content type `ord-fs/json`, the
gateway treats it as a path map. `/` serves `index.html`; an exact path serves
its matching entry; a path with only a matching `path/index.html` redirects to
`/path/`; and `/path/` serves `path/index.html`. A missing path uses `404.html`
with status 404 when present. An invalid map returns 502 `invalid site map`.

The body is a UTF-8 JSON object whose keys are relative, case-sensitive paths
and whose string values are `ord://TXID_VOUT` or bare `TXID_VOUT` pointers.
Paths cannot start with `/` or `content/`, contain empty, `.` or `..` segments,
or contain `\`, `?`, `#`, or control characters. A path is at most 512 bytes.
Maps are limited to 16,384 entries and 4 MiB; duplicate keys and non-string
values invalidate the whole map. A map target with content type `ord-fs/json`
is served as JSON rather than interpreted as another map.

Successful map responses, redirects, and conditional map-entry 304s carry
`X-Site-Map` with the effective map outpoint. A site-root conditional 304
returned after a map fetch failure carries only the ETag among the identifier
and validator headers. Successful and conditional file responses
also carry `X-Origin`, `X-Outpoint`, their own content type and ETag, and the
site's short root cache lifetime. Map errors, including custom 404s, omit
content identifier headers and the ETag. Site-host root, map-path, and `/content/`
responses allow `*` cross-origin reads and expose the applicable mirror
headers. On the API host, an invalid map or missing map path in a versioned
directory keeps `Access-Control-Allow-Origin: *` and advertises `X-Outpoint`,
`X-Site-Map`, `X-Origin` and `X-Ord-Seq` in
`Access-Control-Expose-Headers`. The error omits their values and the ETag.
Map targets enter the site's `/content/` scope, but path serving does not
depend on whether a bounded scope walk was truncated.

### Site config

New sites reserve `_anvil/site.json` for the optional [site config file](../API_REFERENCE.md#site-maps-ordfs-compatible).
On first start, the gateway records sites from the root sites file, operator overlay and registrations.
Existing entries require explicit enablement through
`gateway.site_config_sites`. This protects any ordinary file already listed
at that key from changing the site's responses. The inventory is created
even when `gateway.site_config = "off"`, and later edits to the sites file
leave the inventory intact. Both settings apply after restart.

The operator-only `GET /admin/sites/{entry}/scope` response includes
`site_config` with `present`, `applied`, `reason`, the fallback count in
`fallbacks`, header names in `headers` and diagnostic codes in `issues`.
The reason is `off`, `existing_not_enabled`, `enabled`, `new_site` or
`invalid`. `invalid` covers an absent or unusable configuration.
The operator's `/admin/doctor` report shows a `gateway.site_config` warning for observed issues
and inventory faults. Host warnings show the host, issue code and count.
A corrupt inventory is set aside and rebuilt from the current allowlist.
After a reset or failed write, explicit enablement takes effect on the next clean start.

Wait until all gateways serving the site run v3.11.0 before relying on its
fallbacks or headers. Earlier gateways serve `_anvil/site.json` as an
ordinary mapped file. HSTS requires TLS at the gateway itself.

## Replacing a server without changing identity

Create an encrypted identity bundle while the old server is still available:

```sh
sudo anvil identity export --out /secure/anvil-a.identity --node a
```

The command asks twice for a passphrase of at least 12 characters. Use a
generated passphrase of six or more random words, or one generated by a password
manager; keep the passphrase and bundle in separate places. Automation may pass
its first stdin line with `--passphrase-stdin`. The bundle contains the node
identity WIF, a rebuilt allowlisted `node-a.env`, and `node-a.toml` (including
gateway peers). A gateway bundle also carries the strictly checked, server-wide
`gateway-sites.conf` when present; a standard bundle never does. It never
contains data directories, wallet records, logs, or TLS/ACME keys and
certificates. Move wallet funds before replacement if the node holds funds; the
identity alone cannot restore the wallet's transaction and output records.

These commands are supported for Linux servers. On non-Linux builds, both
identity export and import need `--passphrase-stdin`; terminal passphrase entry
is unavailable. Other platforms are kept buildable, but are not supported
identity migration targets. Treat the TOML as
trusted operational input: knowing the bundle passphrase does not prove who
created it. Import only a bundle exported from your own server. Settings move
as they are, except the new server's own layout: import keeps the new server's
values for `node.data_dir`, `node.api_listen`, `node.listen`,
`gateway.http_listen`, `gateway.https_listen`, `gateway.sites_file`,
`api.tls_cert`, `api.tls_key` and `content.tx_folder`. A key the new server does
not set stays unset, even when the bundle sets it, and the import prints each
key it kept. A value of these keys that cannot be edited in place (a multi-line
value, or a dotted key such as `node.data_dir = ...`) keeps the bundle's value,
and the import prints a warning naming it. Every other path in the bundle's
settings must exist and be appropriate on the new server.

On a freshly deployed replacement, deploy the same node letter and mode first,
copy the bundle there, and import it. Point the API hostname's DNS at the new
server before asking ACME to issue TLS there:

```sh
sudo anvil deploy --nodes a --mode gateway # use the old node letter and mode
sudo anvil identity import /secure/anvil-a.identity
```

Import shows both public keys and requires typing `REPLACE` (`--yes` is the
non-interactive acknowledgement). Existing files are retained as
`.replaced-<UTC timestamp>` backups before replacement. Import restarts the
service and polls the configured local `/status` endpoint for up to 90 seconds,
including a pinned TLS check when configured. If a write, restart, or identity
check fails, import restores every old file (and removes a newly created sites
file), restarts the service, and checks the old identity. A successful import
prints every retained backup path.

If automatic rollback itself fails, import prints a marked manual-recovery block
with the exact paths and commands. Its procedure is equivalent to the following
for each old target, followed by a restart (a target that did not exist before
uses the `rm` command instead):

```sh
sudo cp -- /etc/anvil/node-a.toml.replaced-<timestamp> /etc/anvil/node-a.toml
sudo chmod 0644 -- /etc/anvil/node-a.toml
sudo chown <uid>:<gid> -- /etc/anvil/node-a.toml
sudo rm -f -- /etc/anvil/gateway-sites.conf # only if it was newly created
sudo systemctl restart anvil-a
```

Keep the old server off permanently afterward: two live nodes with one identity
confuse the mesh. Headers and indexes rebuild in the fresh data directory. After
the import and identity check succeed, delete transfer copies of the bundle and
passphrase.

## Clean up or retire SHIP and SLAP advertisements

After changing `node.public_url`, wait for the node to publish at the new URL.
Run `anvil advert list` to see the records for both URLs. Preview the cleanup
with `anvil advert revoke --stale --dry-run`, then run
`anvil advert revoke --stale`. This spends old-domain records and surplus
duplicates. To spend a particular current record, use `--outpoint TXID.VOUT`.

To retire the identity completely, take these steps.

1. On the retiring node, run `sudo anvil identity export --out retired.id`.
   Keep the encrypted export and its passphrase available for the next steps.
2. Stop the retiring node so it stops publishing.
3. On another node you run, make sure its local SHIP and SLAP stores have
   synced the retired records and its wallet can fund the fee. Run
   `anvil advert revoke --identity-bundle retired.id --all --dry-run` there.
   The CLI prompts for the passphrase and sends it over loopback.
4. Review the selection, then run
   `anvil advert revoke --identity-bundle retired.id --all`. Use repeatable
   `--outpoint TXID.VOUT` flags in place of `--all` for selected records.

## TLS and ACME

Gateway mode starts HTTPS on `[gateway] https_listen` (default `:443`) and an
HTTP listener on `http_listen` (default `:80`). Port 80 serves ACME HTTP-01 and
redirects other allowed hosts to HTTPS. Certificates and the ACME account are
cached in `<data_dir>/acme`; only the API host and currently allowed site hosts
are eligible for certificates. The default ACME directory is the production
Let's Encrypt directory, and `acme_accept_tos` defaults to `false`, so an
operator must explicitly accept the CA terms before issuance can succeed.

Optional `acme_email` supplies the ACME account contact. Allowed mesh peers can
replicate short-lived challenge entries so more than one gateway can answer a
validation. A listener bind failure is logged without stopping the node's mesh
or API listener, so use `anvil doctor` to catch an unavailable gateway port.

For direct deployment, use `--acme-accept-tos` and `--acme-email` with
`anvil deploy --mode gateway`; both flags are rejected in standard mode. The
email must contain `@` and cannot contain whitespace or control characters.

`anvil doctor` checks the gateway mode and sites file, each domain's `_ordfs`
TXT answer, ports 80 and 443, the terms switch, cached certificate state and
cache-directory ownership/mode, the closed-network settings, and whether an
allowed peer is connected for challenge replication.
When its local API is unavailable, it reports that failure once and skips only the checks that require the API.

## Check a site's DNS

Run the following for a configured domain on the running gateway.

```sh
anvil gateway site dns example.com
anvil gateway site dns example.com --fresh --json
```

The command uses the operator token to call `GET /admin/sites/{entry}/dns`.
It reports the gateway resolver's A and AAAA answers and the TXT records at
`_ordfs.example.com`. Compare those addresses with the node's reported IPs
using `includes_self`, which means at least one answer matches. The node
caches the report for 60 seconds. `--fresh` requests a new lookup, limited
to one fresh check per domain every 10 seconds. `--json` prints the API
response. See the [admin API](admin-api.md#site-dns).

## Mesh peer exchange

New gateway installs write `[mesh] closed = true` so the mesh only admits
configured member and class peers, even before any peers are configured.
A non-empty `allowed_peers` also closes the mesh. Existing gateway configs
keep their saved settings.

`mesh.closed` governs mesh admission only. Overlay federation follows
`node.public_url` and `overlay.named_peers`.

The gateway peer CLI and admin peer routes use the same saved roster for
mesh seeds, allowed identities, named overlay peers and header fallback
peers. The roster shows configured values, and changes take effect on
restart.

The preferred gateway-to-gateway address is `wss://<api_host>/mesh`. Run
`anvil gateway info` for the exact `anvil gateway peer add` command; it prints
this TLS form first and, while `[node] listen` is enabled, the direct
`ws://<api_host>:8333` form as a compatibility fallback. All peer configuration
surfaces preserve either form exactly as entered.

A v3.8.0 gateway only answers the direct `ws://` form. During a rolling upgrade,
leave both listeners available and switch a configured peer to `wss://` only
after both gateways are upgraded. Once every peer uses TLS, set
`[node] listen = ""`, restart the node, and close inbound port 8333. The mesh
manager continues to run and accept authenticated peers through the 443 route.

The first TLS handshake to `api_host` triggers certificate issuance if no
certificate is cached yet. A peer dial may fail during that bootstrap; its seed
loop retries until issuance completes. Port 80 must remain reachable for the
configured ACME challenge flow.

Gateway mode does not itself publish a mesh address. A gateway with no
`[node] public_url` and no explicit `[mesh] advertise_url` therefore remains
silent even though peer exchange defaults on. A closed gateway mesh never
derives a URL. Set `advertise_url` explicitly if needed. Only allowlisted
heartbeat identities will be dialed. Configured seeds continue to be maintained independently.

## Where `node.public_url` is published

`anvil doctor` and `GET /admin/doctor` report `gateway.public_url`. Its
`published_by` field names each path that carries `node.public_url` beyond the
node's own answers:

- `ship_slap_adverts` (on-chain SHIP/SLAP adverts);
- `uhrp_file_adverts` (on-chain advert for each stored file, see
  [Listing files](storage.md#listing-files));
- `public_mesh_view` (`GET /mesh/nodes` and heartbeats, while the mesh is
  open and the node is listed);
- `peer_exchange` (peer-exchange records derived from the URL);
- `push_subject` (the web push subject sent to push services when
  `node.contact` gives none).

`published_by` is an estimate from the configuration, not a record of what
the node sent. It can miss a draining store (storage turned off with files
still stored) that still advertises its files. It can name
`ship_slap_adverts` for an `overlay.publish_topics` list whose only topic the
node does not host, which publication skips. It can name `peer_exchange`
while the node has no verified address to put in a record.

A node meant to be closed sets `overlay.named_peers`, `mesh.unlisted` or
`mesh.closed`. The row warns only when such a node has a path on that it did
not choose (`public_mesh_view`, `peer_exchange` or `push_subject`), and names
those in `not_chosen`; it never warns about the on-chain adverts. With
`overlay.named_peers` or `mesh.unlisted`, those adverts come only from
`overlay.publish_topics`, an explicit choice. A node closed only by
`mesh.closed`, with an empty `overlay.publish_topics`, publishes its SHIP/SLAP
adverts (with `overlay.enable_gasp_sync` on and a `node.public_url` set) and
its file adverts by default
(see [Listing files](storage.md#listing-files)), and the row does not warn
about them; set `overlay.publish_topics` to choose.
An open public gateway passes. A closed node that chose to list passes only
when no unchosen path is on: with push on and no `node.contact`,
`push_subject` still warns when `node.public_url` gives a usable push subject. The URL is always used in the node's own answers:
storage, `/app` redirects and payment channel terms.

## Gateway rates

Two rate limits are part of gateway mode's traffic shaping. Configure them with
the restart-only settings `gateway.txt_rate_per_sec`, `gateway.txt_rate_burst`,
`gateway.site_rate_per_sec`, and `gateway.site_rate_burst`; their defaults are
5/s with burst 20 and 50/s with burst 200. See [Settings](settings.md) for
bounds and the other gateway cache, timeout, index, and registration limits.

| Limit | Rate | Burst | Applies to |
|---|---|---|---|
| TXT flood guard | 5/s | 20 | `_ordfs` TXT lookups for a Host with no `domain` entry in the sites file (it can only possibly match through an `origin` entry) — bounds how fast an arbitrary Host header can drive new DNS lookups. Only ever consulted on a genuine resolver cache miss; a cached answer is never throttled, however busy this guard's global bucket is. |
| Site traffic limiter | 50 req/s | 200 | Per-client requests to a site's own content (`/` and `/content/...`), independent of the TXT flood guard above. Respects `trust_proxy` the same way the node's own API rate limiter does. |
