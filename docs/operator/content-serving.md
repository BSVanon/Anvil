# Operator Guide — Which Content the API Serves

`[content] serve` decides which on-chain content this node's API answers on its `/content`
routes. By default a node serves any inscription anyone asks for. A node that should serve
only its own app, or a gateway that should serve only its own sites, can narrow that, or
close the routes altogether.

```toml
[content]
serve = "scoped"                   # "all" (the default), "scoped" or "off"
allow_origins = ["<txid>_0"]       # used only when serve = "scoped"
```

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
app's origin (for `/explorer`, your `[api] explorer_origin`) in `allow_origins`. The switch
does not change what a gateway's site hosts serve (see [Gateway sites](#gateway-sites)), and
it does not apply to proof data such as `/tx/{txid}/beef` or to overlay lookups.

## Allowed origins and their scope

In `"scoped"` mode the allowed origins are, in this order:

1. `[content] allow_origins`;
2. `[content] track_origins`;
3. on a gateway, every origin its sites file allows: each `origin` entry, and the origin
   each `domain` entry's TXT record names.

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

- the plain form gets `404` with the body `parse inscription: no inscription found in
  output N` — the answer for an output that holds no inscription;
- the sequence forms get `404` with the body `origin not tracked by this node` — the answer
  for an origin this node does not track.

A request that is not an outpoint at all (not 64 hex characters, or an output number that
is not a plain decimal) gets `400 invalid txid` in `"scoped"` and `"off"` modes. Refusals are
counted in `/status` and `/stats` (below).

## How requests stay cheap

A request never starts a scan or a fetch for something it will not serve. Each `/content`
request costs at most a lookup in a prebuilt index and, for the folder rule, one `stat` of
`<tx_folder>/<txid>.tx`; the file itself is read and hashed only when it is new, has
changed, or was last checked more than 5 minutes ago.

The index is built in the background, two scans at a time:

- at start;
- when the allowed origins change (a gateway's sites-file reload, or a TXT record naming
  another origin);
- when an allowed origin's latest version changes (read every 30 seconds);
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
no `content` field at all.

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
- **Memory:** about 170 bytes per indexed outpoint, so about 34 MB at the cap, plus about
  35 bytes per outpoint for a moment while a new index replaces the old one. A scan in
  progress also holds the content it fetched, up to its 32 MiB budget, and reads through
  the node's existing content cache.

## Gateway sites

A gateway's site hosts keep their own content scope (`[gateway] content_scope`) in every
mode. **`"off"` closes only the API's `/content`**: each site is still served on its own
domain. A gateway with `content_scope = "any"` still serves any outpoint on its site hosts,
whatever `serve` says; keep `content_scope = "site"` (the default) for a gateway that should
serve only its own sites.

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
