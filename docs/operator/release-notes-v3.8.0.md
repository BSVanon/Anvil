# Anvil v3.8.0 release notes

## Fixed

Requests to authenticated routes have their bodies bounded and admitted before
signature verification.

Public HTTP errors now use fixed client-facing wording while detailed causes
remain in operator logs. Payment refusals keep their per-code retry, replace,
or do-not-pay-again instructions. Overlay error wording deliberately differs
from the canonical TypeScript server, which echoes `error.message`; statuses,
error codes and response headers remain unchanged for client interoperability.

## Broadcast contract notice

`POST /broadcast?arc=true` and wallet broadcasts now resolve ambiguous or
refused resubmissions against transaction-status sources. A txid-bound
`SEEN_ON_NETWORK`, or `MINED` with a positive block height, is returned as an
accepted broadcast with `arc.already_known=true`. Payment, x402, and BRC-121
submission paths do not enable this behavior.

`DOUBLE_SPEND_ATTEMPTED` is non-final. Unless the status probe finds the same
transaction mined, `/broadcast` now derives it as `queued` instead of
`rejected`. Clients with a conclusive-rejection branch for that value must
move it to their retry or status-check branch.
