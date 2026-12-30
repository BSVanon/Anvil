# Operator Guide — Where Raw Transactions and Proofs Come From

This explains the two things a node tries, in order, when it needs a transaction's raw
bytes or its merkle proof and doesn't already have them cached or reachable over its own
P2P connection: a local folder you control, then a short list of outside providers. Both
are controlled from `anvil.toml`.

## The local transaction folder

To keep a proof on this node, POST its BEEF to `/broadcast`. The node checks it
against its own headers and keeps it for `GET /tx/{txid}/beef`. `/content` does
not read that cache, so inscription pages still need the transaction folder or
an outside source.

If you run a service that already keeps its own permanent copy of every transaction it
cares about, point the node at that folder and it will be read before any outside
provider is ever asked.

```toml
[content]
tx_folder = "/absolute/path/to/your/tx/folder"
tx_folder_max_bytes = 100000000
tx_folder_min_free_bytes = 1073741824
```

- `tx_folder` is empty (off) by default. When set, it must be an absolute path. If it is
  inside the data directory, the daemon creates a missing folder at startup. Otherwise it
  logs one warning naming `content.tx_folder` if the folder is missing, inaccessible or
  not a directory. An inspection failure includes an error class. Reads miss until the
  configured folder is usable.
- `tx_folder_max_bytes` caps how large a single file may be before the node refuses to read
  it; the default, 100,000,000 bytes, matches the miners' published per-transaction limit.
- `tx_folder_min_free_bytes` requires 1 GiB free space before a folder write by default.
- **File format:** one file per transaction, named `<txid>.tx` — exactly 64 lowercase hex
  characters followed by `.tx`. The contents are the raw transaction, in binary, not hex.
  Any other filename is never read.
- **Write atomically.** Whatever writes into this folder should write to a temporary name
  first and then rename it into place as `<txid>.tx`, so the node never sees a partially
  written file. The node only ever opens the exact final name — it never looks inside a
  temporary file.
- **Permissions and writes.** The account the node runs as needs read access to this directory and
  its files. The node writes here only through the operator's `anvil txfolder` command or
  `PUT /admin/tx/{txid}` and `POST /admin/tx`, only when the folder is inside its data directory, and always by
  writing a temporary file and then atomically renaming it. When `anvil txfolder` is started as root,
  it drops to the non-root owner of `node.data_dir` before opening input files or doing any folder work;
  those input files therefore must be readable by that service account. A root-owned data directory is
  refused.
- Only regular files are read. A FIFO, device or other special file is a miss, including a
  link that opens a special file. A file that doesn't match the name pattern, is missing,
  is larger than the configured cap, or whose contents don't actually hash to the name
  it's filed under is also a miss — the node moves on to its next source. Nothing is ever
  cached as a failure, so a file that shows up a moment later is picked up on the next
  request.
- **Memory note:** the content-serving code path works with hex strings internally, which
  costs roughly twice a transaction's raw size, plus the usual overhead of a second copy
  while converting. The folder can admit a transaction up to its configured cap (100 MB by
  default), which is larger than the outside-provider reply cap. Its bytes and converted
  form are held in memory while it is served, so concurrent requests for a large folder
  transaction can use several times its raw size per request.
- On a node with `[content] serve = "scoped"`, a transaction in this folder may be served
  on its own, without being in any allowed origin's scope. See
  [Which Content the API Serves](content-serving.md).

## The outside provider list

When neither this node's own sources nor the local folder above have a transaction or its
proof, the node asks a short list of outside block explorers, in order, moving to the next
one only when the one before it fails, is unreachable, or returns something that doesn't
actually check out.

```toml
[providers]
order = ["whatsonchain", "bananablocks", "bitails"]
# whatsonchain_url = "https://your-own-mirror.example"
# bananablocks_url = "https://your-own-mirror.example"
# bitails_url = "https://your-own-mirror.example"
```

- `order` defaults to WhatsOnChain, then BananaBlocks, then Bitails — the order shown
  above. You may reorder it, or drop a provider by leaving it out, but the list can't be
  empty, and every name must be one of the three above, listed at most once.
- The three `*_url` settings are optional overrides, mainly useful for testing or for
  pointing at your own self-hosted mirror of one of these services; leave them unset to use
  each provider's normal public address. Give only a base URL: an override containing a
  query string or fragment is refused because request paths are appended to it.
- The overrides apply to provider-list raw-transaction, proof and spent-status requests,
  and the WhatsOnChain override also applies to a BEEF fetch's transaction-height lookup.
  They do not move legacy WhatsOnChain calls such as the transaction-status probe or the
  content block-metadata helpers.
- WhatsOnChain raw transactions come only from its `/tx/{txid}/hex` endpoint.
- Every raw transaction, from any of these providers (and from the local folder above), is
  checked against the transaction ID that was asked for before it's accepted — bytes that
  don't match are treated as that source failing, not as a wrong answer that gets served.
  Every proof, from any provider, is checked against this node's own header chain before it
  is cached or served. A malformed proof, or a proof for the wrong block, is that provider's
  failure: the node moves on to the next proof entry and then the next provider.

### Rate limits

Each provider's free tier allows only so many requests per second or per day. One shared
gate paces every raw-transaction, proof, height and spent-status request made through that
provider client. If every usable provider is inside its ordinary request gap, the fetch
waits for the earliest slot within its deadline and then tries every eligible provider
again.

| Provider | Normal pace | Daily cap |
|---|---|---|
| WhatsOnChain | 3 requests/second | none |
| BananaBlocks | 240 requests/minute | none |
| Bitails | 10 requests/second | 1,000 requests/day |

If a provider responds with "too many requests," the node skips it for the time the
provider asked to wait (or one minute, if it didn't say), then tries it again normally.
Raw-transaction and proof fetches do not wait through that 429 hold, and never wait through
a daily cap. Spent-status resolution may wait through a 429 hold only after every provider
has failed, but also never waits through a daily cap. Bitails' daily count is held only in
memory: it resets at the start of each UTC day and also starts at zero after a node restart.

### BEEF failures and worst-case latency

On a cache miss, `GET /tx/{txid}/beef` gives the provider raw-transaction phase up to 30
seconds, then gives the provider height-and-proof phase another 30 seconds. ARC attempts
and local parsing or verification add their own time, so with every source waiting or
failing the request can take roughly a minute plus ARC time. A client disconnect does not
cancel a BEEF fetch, but these provider deadlines keep its pacing waits bounded.

When providers return proofs but none checks out against this node's headers, the route
returns `404` with the body `no BEEF available`
and does not cache anything. That is different from the `unconfirmed` text used only when
an upstream record positively identifies this transaction as unconfirmed.
