# Operator Guide — Which Content the API Serves

`[content] serve` decides which on-chain content this node's API answers on its `/content`
routes. By default a node serves any inscription anyone asks for. A node that should serve
only its own app, or a gateway that should serve only its own sites, can narrow that, or
close the routes altogether.

## Isolated content hosts

When `content.isolated_host` is configured, each inscribed application's label
host is its browser origin. Opening another application's `/content` page or
frame from a label host redirects to the other application's label host. Other
foreign content can still load there as an asset and carries
`Content-Security-Policy: sandbox`. An application with several inscribed
pages keeps one origin by reaching them through its site-map directory paths or
as tracked versions of its origin.

## Content on gateway IP hosts

HTTPS `/content/` responses served on a gateway's configured API IP hosts carry
the following header. It also applies on the API listener when the Host matches
a configured API IP.

```http
Content-Security-Policy: sandbox allow-scripts allow-forms allow-popups allow-popups-to-escape-sandbox allow-downloads allow-modals
```

The gateway's plain-HTTP listener on port 80 answers ACME HTTP-01 challenges
and redirects other requests for allowed hosts to HTTPS (308). The redirect
carries no content payload or sandbox header.

An IP host has no per-site browser origin. The sandbox gives each page an
opaque origin so it can't share browser storage or cookies with other sites
or with the API. An app that needs browser storage or cookies needs a name,
either a site domain or a label host.

## Public or private node

A public node uses `all` (the default) and serves every public app and site from anywhere.
A private node uses `scoped` and serves only its own scope. That scope fills from its local
transaction folder, hosted sites, registrations, `allow_origins`, and the configured explorer
origin. To install a private server, pass `--set content.serve=scoped`.

```toml
[content]
serve = "scoped"                   # "all" (the default), "scoped" or "off"
allow_origins = ["<txid>_0"]       # used only when serve = "scoped"
cache_max_bytes = 268435456         # in-memory cache budget (256 MiB)
```

## In-memory cache

`content.cache_max_bytes` limits the bytes held by each in-memory content cache.
It defaults to `268435456` (256 MiB); set it to `0` to serve content without
caching it. Entries are served from the parsed-content cache for at most 24
hours; expired entries are reclaimed as new items arrive. An item larger than
one sixteenth of the configured budget is served normally but is not cached, so
a single large item cannot consume a disproportionate share of the cache. The
same limit independently bounds raw transactions retained from blocks fetched
over the BSV P2P network; each cache stays within its budget, and a block over
half the limit is fetched but not kept. A block fetched over P2P is used only
when its header hash matches the requested block and its transactions match the
header's merkle root; otherwise the next peer is tried.

## The three modes

- **`"all"`** (the default): any on-chain content, exactly as before this setting existed.
  Nothing new is built or started, and every answer is byte for byte what it was.
- **`"scoped"`**: a target outpoint is served only when
  1. its transaction is in your [local transaction folder](content-sources.md#the-local-transaction-folder)
     (`tx_folder`), and the file hashes to its txid; or
  2. it is in the content scope of an **allowed origin** (below).
- **`"off"`**: none. Every API `/content` request gets the not-found answer.

Any other value is a configuration error: the node will not start. Setting `allow_origins`
while `serve` is not `"scoped"` logs a warning at startup, and the list is ignored.

The switch covers every form of the API's content route: `/content/<txid>`,
`/content/<txid>_<vout>`, `/content/<origin>?seq=N` (including `?seq=-1`) and the
`/content/<outpoint>:N` path form. `/app/{name}` and `/explorer` only redirect to
`/content/<origin>`, so they work in `"scoped"` mode when that origin is allowed: list the
app's origin in `allow_origins`; the configured `[api] explorer_origin` is included automatically.
The switch
does not change what a gateway's site hosts serve (see [Gateway sites](#gateway-sites)). It
also does not narrow `/tx/{txid}/beef` or the tip data `/data` and `/data/subscribe`
can carry — see
[What the switch does not narrow](#what-the-switch-does-not-narrow) below — or overlay
lookups.

## What the switch does not narrow

Three routes can carry full transaction bytes, inscriptions included, in every mode —
`"scoped"` and `"off"` included. None exist for content hosting — they serve Anvil's
SPV/proof contract and its tip-gossip delivery — so this switch does not gate any of
them:

- **`GET /tx/{txid}/beef`** (`internal/api/handlers_beef.go`) takes any txid and returns
  that transaction's BEEF: the full raw subject transaction — every output script, so an
  inscription envelope or a B:// `OP_RETURN` is included verbatim — plus its merkle path
  once mined, or its full raw unproven ancestors until then. A binary
  (`application/octet-stream`) reply carries both the `X-BEEF-Source` and
  `X-BEEF-Subject-Proven` headers; a JSON reply carries `source` in the body instead, and
  only `X-BEEF-Subject-Proven` as a header. Neither is under the inscription's own content
  type, so unlike `/content` this cannot be embedded as `<img src>` or loaded as a page. On
  a cache miss the node fetches the transaction from its configured sources and tries to
  write it to its on-disk proof store before serving, regardless of `[content] serve`; a
  failed write is only logged — it does not stop the reply.
- **`GET /data?topic=ordtip:v1`** can carry a tracked origin's tip BEEF, when it fits the
  envelope payload cap: `internal/ordtrack/gossip.go`'s `publish` signs it in, and
  `cmd/anvil/tracking_wire.go`'s `tipPublisher` stores every tip this node verifies and
  publishes in the same envelope store `/data` reads from (one `*envelope.Store`, shared
  by both at construction in `cmd/anvil/main.go`). Storage applies to any valid envelope
  within `[envelopes] max_ephemeral_ttl` — tip or not, this node's own or a peer's
  — and that is unconditional on topic too: `internal/gossip/handlers.go`'s `onData`
  ingests every incoming envelope before it checks whether this node tracks the origin
  named in it. So an `ordtip:v1` hint gossiped by any mesh peer, for any origin that peer
  tracks, lands here, whether or not this node's own `track_origins` names that origin,
  and in every `serve` mode. With the default cap, a standard tip's one-hour TTL
  (`internal/ordtrack/gossip.go`'s `tipTTL`) fits whole, so it answers `/data` for its
  full hour.
- **`GET /data/subscribe?topic=ordtip:v1`** (`internal/api/sse.go`) streams that same kind
  of tip envelope live, over SSE, as each one arrives. It is not a history query — a
  subscriber only ever sees envelopes that arrive after it connects. For a tip from a mesh
  peer, `/data`'s storage rules do not apply to it: `internal/gossip/handlers.go`'s
  `onData` notifies this route's hub (`internal/api/sse.go`'s `envelopeHub`) right after it
  tries `envelope.Store.Ingest`, but not conditionally on that succeeding, so a peer's tip
  the store rejects — past `max_ephemeral_ttl`, say — can still reach a subscriber. A tip
  this node generates for an origin it tracks is different: `cmd/anvil/tracking_wire.go`'s
  `tipPublisher` hands it to the mesh and to this route only once the store has admitted
  it, so with `max_ephemeral_ttl` below a standard tip's hour this node's own tips reach no
  subscriber at all. No `serve` mode affects either path.

None of these routes is gated here: a wallet or proof-builder fetches BEEF for any payment
transaction, and gating any of them by the content-serving scope index would break that for
every scoped or off node. A separate control to stop a node relaying full transaction bytes
through these routes is planned — not part of this release.

## Allowed origins and their scope

In `"scoped"` mode the allowed origins are, in this order:

1. Explicit `[content] allow_origins`.
2. The effective `[api] explorer_origin` fallback, when it is a valid outpoint.
3. `[content] track_origins`.
4. On a gateway, the allowed site roots, including explicit origins and origins
   resolved from domain TXT records.

With `gateway.index_max_origins = 1` and an empty `[content] allow_origins` list,
the explorer fallback can take the only slot.

An origin's **scope** is exactly what a gateway site is served by:

- the origin itself, its latest version and its earlier versions (as version tracking
  knows them; an untracked origin is its own only version);
- every `/content/<txid>_<vout>` reference their HTML, CSS, JavaScript, SVG or JSON makes,
  and the references those files make, followed up to 4 levels deep, at most 2,000
  outpoints and 32 MiB of content per origin.

So an app whose page loads six other inscriptions by `/content/<outpoint>` is served whole
once its origin is allowed, and an inscription nothing in its scope references is not.

The sequence forms (`?seq=N`, `?seq=-1`, `:N`) serve every version of an allowed origin the
node tracks from the moment it is allowed: they need no scan. To serve an app's newest
version through `?seq=-1`, list its origin in `track_origins`.

## What a refused request gets

The same answer the route gives for content it cannot find, with nothing to mark it as
refused:

- A plain content miss, such as an output with no inscription, and a plain
  request outside the configured scope both get `404 content not found`.
  The response uses one neutral body for every output index.
- A sequence request for an untracked or out-of-scope origin gets
  `404 origin not tracked by this node`. If a sequence resolves to an output
  whose content is missing, the reply is `404 content not found`.

A request that is not an outpoint at all (not 64 hex characters, or an output number that
is not a plain decimal) gets `400 invalid txid` for the plain form, `400 invalid origin` for
the sequence forms. This is a malformed request, not a policy refusal, so unlike the two
`404`s above it is never counted in `/status` or `/stats` (below).

Because a refused request and a real miss look the same to the caller on purpose, a
`content not found` does not tell you which one it was. To see refusals, read `/status`
`content.refused`, run `anvil doctor`, or call `GET /admin/sites/<entry>/scope`.

## How requests stay cheap

A request never starts a scan or a fetch for something it will not serve. Each `/content`
request costs at most a lookup in a prebuilt index and, for the folder rule, one `stat` of
`<tx_folder>/<txid>.tx`; the file itself is read and hashed only when it is new, has
changed, or was last checked more than 5 minutes ago.

The index is built in the background, two scans at a time:

- at start;
- when the allowed origins change (a gateway's sites-file reload, or a TXT record naming
  another origin);
- when an allowed origin's latest version changes — read every 30 seconds (the poll); a
  new version can take up to about 30 seconds plus scan time to be picked up, not
  instantly;
- the same poll catches a rollback too — an origin's latest version reverting to an
  earlier one, or to one outside its old history — and, for an origin with more than 500
  versions, each new version moving the 500-version window past the oldest versions a scan
  was rooted at. The stale scan is dropped at once, its
  new roots (the origin and its current version history) published right away, but
  anything only that scan had reached — a page's own images, scripts or other referenced
  inscriptions, even a surviving version's — stays refused until a fresh scan for the new
  version lands: the same up to about 30 seconds plus scan time as any other version
  change, not instantly either;
- after a scan that could not fetch everything, again after 1 minute, doubling up to
  1 hour.

## Warming

Until every allowed origin has been scanned, the node refuses whatever it has not indexed
yet; it never falls back to serving everything. An allowed origin itself, and its
versions, are served at once.

`/status` and `/stats` show the progress under `content`:

```json
"content": {
  "serve": "scoped", "refused": 17,
  "index": "warming", "origins": 3, "origins_scanned": 1,
  "origins_incomplete": 0, "origins_refused": 0,
  "outpoints": 412, "outpoints_cap": 200000
}
```

`index` becomes `"ready"` once every listed origin has been scanned for its latest version,
or refused at a cap. `origins_incomplete` counts scans that hit a fetch error or timeout;
they are retried. An `"off"` node shows only `serve` and `refused`, and an `"all"` node has
no `content` field at all. A `"scoped"` node with no allowed origin at all — no
`allow_origins`, `track_origins`, `tx_folder`, or gateway site — has nothing to scan, so it
reports `"ready"` with `origins: 0` immediately, and serves nothing; the startup log's zero
counts are the only other sign of this.

## Bounds and memory

- **Origins:** at most 1,000 allowed origins, taken in the order above. Any past that are
  refused, logged, and counted in `origins_refused`.
- **Outpoints:** at most 200,000 outpoints held across all origins. Each origin's scope is
  already at most 2,000 outpoints; the index counts each origin's own, so an outpoint two
  origins share counts twice, and an origin's versions count once more beside its scope. An
  origin whose scope does not fit is refused whole and logged: the plain form serves nothing
  of it, while its sequence forms, which take no room in the index, still serve its
  versions. It is tried again when an allowed origin is dropped, making room, or when it
  gets a new version.
- **Failed fetches:** at most 10,000 outpoints remembered as having recently failed to
  fetch, shared across every origin's scan rather than counted per origin. Each is held off
  for 1 minute from when its fetch failed. At the cap, every entry past its minute is
  forgotten to make room for a new one, or, if none is, the one nearest to expiring (the
  smallest outpoint among equals); an origin that is no longer allowed, or that rolls back,
  forgets its last scan's outpoints from this cache too, rather than wait for them to
  expire on their own.
- **Memory:** about 170 bytes per indexed outpoint, so about 34 MB at the cap for the
  outpoint index itself, plus about 35 bytes per outpoint for a moment while a new index
  replaces the old one. The failed-fetch cache above adds about 190 bytes per entry, so
  about 2 MB at its own cap. A scan in progress also holds the content it fetched, up to
  its 32 MiB budget, and reads through the node's existing content cache.

## Gateway sites

A gateway's site hosts keep their own content scope (`[gateway] content_scope`) in every
mode. **`"off"` closes only the API's `/content`**: each site is still served on its own
domain. A gateway with `content_scope = "any"` still serves any outpoint on its site hosts,
whatever `serve` says; keep `content_scope = "site"` (the default) for a gateway that should
serve only its own sites. `content_scope` always wins this precedence: when `serve` is
narrowed (`"scoped"` or `"off"`) and any site is configured with `content_scope = "any"`,
the node logs a warning once at startup, naming the site, and `anvil doctor` repeats it; the
warning is informational only and changes nothing about what is served.

On a `"scoped"` gateway, the API host serves its sites' scope too, since the sites' origins
are allowed origins.

## Examples

A gateway that serves only its own sites, and transactions its own app saves:

```toml
[gateway]
enabled = true
api_host = "gateway.example.org"
# content_scope = "site"           # the default: each site serves only its own scope

[content]
serve = "scoped"
tx_folder = "/absolute/path/to/your/tx/folder"
```

A public node that serves its own app and nothing else:

```toml
[content]
serve = "scoped"
allow_origins = ["<your app's origin txid>_0"]
# track_origins = ["<your app's origin txid>_0"]   # also serve its newest version at ?seq=-1
```

`allow_origins` and `track_origins` are read at startup; a gateway follows its sites file
within seconds of a reload.
