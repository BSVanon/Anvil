# Operator Guide — Where Raw Transactions and Proofs Come From

This explains the two things a node tries, in order, when it needs a transaction's raw
bytes or its merkle proof and doesn't already have them cached or reachable over its own
P2P connection: a local folder you control, then a short list of outside providers. Both
are controlled from `anvil.toml`.

## The local transaction folder

If you run a service that already keeps its own permanent copy of every transaction it
cares about, point the node at that folder and it will be read before any outside
provider is ever asked.

```toml
[content]
tx_folder = "/absolute/path/to/your/tx/folder"
tx_folder_max_bytes = 100000000
```

- `tx_folder` is empty (off) by default. When set, it must be an absolute path. The node
  does not need the folder to exist at startup — it logs one warning and treats every read
  as a miss until the folder appears.
- `tx_folder_max_bytes` caps how large a single file may be before the node refuses to read
  it; the default, 100,000,000 bytes, matches the miners' published per-transaction limit.
- **File format:** one file per transaction, named `<txid>.tx` — exactly 64 lowercase hex
  characters followed by `.tx`. The contents are the raw transaction, in binary, not hex.
  Any other filename is never read.
- **Write atomically.** Whatever writes into this folder should write to a temporary name
  first and then rename it into place as `<txid>.tx`, so the node never sees a partially
  written file. The node only ever opens the exact final name — it never looks inside a
  temporary file.
- **Permissions.** The account the node runs as needs read access to this directory and
  its files. It never writes to this folder itself.
- A file that doesn't match the name pattern, is missing, is larger than the configured
  cap, or whose contents don't actually hash to the name it's filed under, is treated as a
  miss — the node moves on to its next source, the same as if the file weren't there at
  all. Nothing is ever cached as a failure, so a file that shows up a moment later is
  picked up on the very next request.
- **Memory note:** the content-serving code path works with hex strings internally, which
  costs roughly twice a transaction's raw size, plus the usual overhead of a second copy
  while converting. A transaction near the size cap above will briefly use several times
  its raw size in memory while being served. This is existing behavior, unrelated to where
  the bytes came from, and isn't changed by using this folder.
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
  each provider's normal public address.
- Every raw transaction, from any of these providers (and from the local folder above), is
  checked against the transaction ID that was asked for before it's accepted — bytes that
  don't match are treated as that source failing, not as a wrong answer that gets served.
  Every proof, from any provider, is only ever used after being checked against this node's
  own header chain before it is cached or served; a proof for the wrong block simply fails
  that check and is never used.

### Rate limits

Each provider's free tier allows only so many requests per second or per day. The node
paces its own requests to each provider so it never exceeds these limits on its own, and
backs off further — skipping that provider until it recovers — whenever a provider itself
says to slow down.

| Provider | Normal pace | Daily cap |
|---|---|---|
| WhatsOnChain | 3 requests/second | none |
| BananaBlocks | 240 requests/minute | none |
| Bitails | 10 requests/second | 1,000 requests/day |

If a provider responds with "too many requests," the node skips it for the time the
provider asked to wait (or one minute, if it didn't say), then tries it again normally.
Bitails' daily count resets at the start of each UTC day. None of this pacing blocks a
request that's in progress — a paced-out or capped-out provider is simply skipped in favor
of the next one on the list, the same as if it had failed outright.
