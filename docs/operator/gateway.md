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
with `ERR_GATEWAY_SITE_INVALID` in the node's log, and the gateway keeps serving its last good
sites list.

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
curl -fsSL https://raw.githubusercontent.com/BSVanon/Anvil/v3.9.10/scripts/install.sh | sudo env ANVIL_MODE=gateway ANVIL_API_HOST=gateway.example.org ANVIL_ACME_ACCEPT_TOS=true ANVIL_ACME_EMAIL=ops@example.org bash
```

`ANVIL_ACME_ACCEPT_TOS` accepts `true` or `false`; `true` records consent in
the new gateway config. Omit it to leave certificate issuance disabled. These
values only affect a new config, so an upgrade leaves existing ACME and
messaging settings unchanged.

A gateway never spends from the node wallet on its own (no adverts, and tip
updates use the free path), so the installer skips the funding screen for
gateway mode — it prints one line instead, pointing at `anvil info` for the
node's address if you want it later.

For a fully unattended run (no terminal — cron, cloud-init, a provisioning
tool), add `ANVIL_UNATTENDED=1` to the command above. The identity-backup
screen is skipped and the private key is never printed; back it up from the
printed `.env` path yourself. See [the Install section of README.md](../../README.md#unattended-install)
for the full variable list.

## Routing order

Every request to a gateway-enabled listener is dispatched by its Host header, normalised
first (lower-cased, any `:port` stripped, one trailing dot stripped — so `Admin.Example.ORG`,
`admin.example.org:9333` and `admin.example.org.` all compare equal). The HTTPS listener
has one additional first route:

1. **On the HTTPS listener only, the Host equals `api_host` and the path is exactly
   `/mesh`** — the request reaches the authenticated mesh handler. Site hosts, loopback
   hosts and the plain operator/API listener do not get this special route.
2. **The Host equals `api_host`, or is a loopback name** — `localhost`, an IPv4 literal
   anywhere in `127.0.0.0/8`, or `::1` (bracketed or not, with or without a port) — the
   request reaches this node's own API.
3. **Otherwise, if the Host is an allowed site** (an entry in the sites file, or an origin the
   Host's `_ordfs` TXT record names), the request reaches that site's content.
4. **Anything else** gets a plain 404.

The loopback rule exists so the local CLI and `anvil doctor` keep working on a gateway node —
they reach the API at `http://127.0.0.1:9333` and `http://localhost:9333` regardless of what
`api_host` is configured to. It adds no exposure: the API is already fully public at
`api_host`, so a loopback caller reaching the same API changes nothing about what's exposed,
only where from.

**An empty `api_host` is never a wildcard.** With no `api_host` configured, only a loopback
Host reaches the API — every other Host falls through to step 2 (and 404s there unless it
happens to be an allowed site). This is a fail-closed design: a gateway node should never end
up silently exposing its full API under an arbitrary Host header just because `api_host` was
left unset. In practice this case shouldn't arise — `api_host` is required whenever
`[gateway] enabled` is true (see below) — but the Router itself enforces the fail-closed rule
unconditionally, not just when configuration happens to be correct.

## `api_host`: default and failure rules

`api_host` is resolved once, when the config is loaded:

- **If unset,** it defaults to the host of `[node] public_url`. Overlay federation calls this
  node at `public_url`, so leaving `api_host` unset on a node that already sets `public_url`
  (the common case for a node turning gateway mode on) gets a working, consistent value for
  free.
- **If `[gateway] enabled` is true and api_host still can't be resolved** — both `api_host`
  and `public_url` are empty — config loading fails outright, with a clear message. A gateway
  node with no reachable `api_host` would mean the routing order above never reaches its own
  API via any configured name, which is never the intended state.
- **If both `api_host` and `public_url` are explicitly set and their hosts disagree,**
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

Map responses carry `X-Site-Map` with the effective map outpoint. Served files
also carry `X-Origin`, `X-Outpoint`, their own content type and ETag, and the
site's short root cache lifetime. Site-host root, map-path, and `/content/`
responses allow `*` cross-origin reads and expose the applicable mirror
headers. Map targets enter the site's `/content/` scope, but path serving does
not depend on whether a bounded scope walk was truncated.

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
as they are, including listener, data, TLS, content, and sites-file paths; every
path named by the old settings must exist and be appropriate on the new server.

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

## Mesh peer exchange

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
silent even though peer exchange defaults on. In a closed gateway mesh,
`allowed_peers` also prevents URL derivation: configure `advertise_url`
explicitly if it is needed, and only allowlisted heartbeat identities will be
dialed. Configured seeds continue to be maintained independently.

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
