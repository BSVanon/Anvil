# Anvil v3.8.0 release notes

## Fixed

- The content caches now have a memory budget (`content.cache_max_bytes`, default
  256 MiB, each): parsed content and the raw transactions kept from blocks fetched
  over P2P; items over one sixteenth of it are served without being cached, and a
  block over half of it is not kept. A block fetched over P2P is used only when
  its header hash matches the requested block and its transactions match the
  header's merkle root.

Requests to authenticated routes have their bodies bounded and admitted before
signature verification.

The BRC-31 authentication handshake now rejects a declared body over 64 KiB
with 413. Message bodies retain their 1 MiB limit.

Verified spent-status checks walk available providers before returning
`unspent`. A reported spend is returned only after its transaction, matching
input, and script era verify; two independent no-spend answers are required for
`unspent`. The walk has a 30-second deadline, and an unverifiable claimed spend
counts as no answer.

Accepted direct-payment transaction IDs now have a durable replay record under
the data directory. The record retains a payment for at least 24 hours and
until 290 blocks after acceptance, or for at most 14 days. If that record is
unavailable, new direct payments get 503 `ERR_PAYMENT_REPLAY_FULL` before
broadcast and can retry the same transaction later.

A payment buys one attempt and node fees are not refunded after acceptance,
including when the paid request fails, the connection drops, or the node
restarts. The documented same-request recovery cases remain the exception.

Public HTTP errors now use fixed client-facing wording while detailed causes
remain in operator logs. Payment refusals keep their per-code retry, replace,
or do-not-pay-again instructions. Overlay error wording deliberately differs
from the canonical TypeScript server, which echoes `error.message`; statuses,
error codes and response headers remain unchanged for client interoperability.

## Broadcast contract notice

`POST /broadcast?arc=true` and wallet broadcasts now resolve ambiguous or
refused resubmissions against transaction-status sources. A txid-bound
`SEEN_ON_NETWORK`, or `MINED` with a positive block height, is returned as an
accepted broadcast with `arc.already_known=true`. Paid submission paths also
resolve duplicate or already-known answers with an exact-txid status probe
under their existing bounds. An uncertain direct payment retains its
same-request recovery record, and a BRC-121 journal entry binds its request and
price so a different request is refused as replayed.

`DOUBLE_SPEND_ATTEMPTED` is non-final. Unless the status probe finds the same
transaction mined, `/broadcast` now derives it as `queued` instead of
`rejected`. Clients with a conclusive-rejection branch for that value must
move it to their retry or status-check branch.
