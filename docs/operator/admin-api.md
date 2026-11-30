# Admin API

The admin API mirrors operations that the unprivileged node process can safely
perform. Authenticate with BRC-31 using an identity listed in
`api.operator_keys`, or with the node's operator token. Missing authentication
returns 401; an authenticated BRC-31 identity that is not listed returns 403.

The API provides node and doctor status, effective settings, restart requests,
gateway sites, gateway peer settings, and read-only automatic-update status
under `/admin/`. `PATCH /admin/settings` writes only the data-directory overlay.
Operator identities changed through the API apply immediately. Changes made by
`anvil config set` or `anvil config unset` apply within five seconds without a
restart. An empty operator identity list can only be set from the CLI. Other
settings report that they apply on restart.

For automation, these CLI reads have stable machine output:

- `anvil gateway site list --json`
- `anvil gateway peer list --json`
- `anvil doctor --no-fix --json`

`GET /admin/node` is a superset of `anvil info --json`; `identity_key` is the
parity field. `GET /admin/doctor` is a superset of
`anvil doctor --no-fix --json`. The route's `config_warnings` are the warnings
of the configuration the daemon loaded when it started; the CLI's `warnings` are
those of the configuration on disk now. They match exactly while the configuration
is unchanged since the daemon started. After a live edit, `runtime_warnings`
reports a rejected settings generation, and a restart brings the two back in line.
`runtime_warnings` holds daemon-only findings. The route also includes `healthy`
and `checks`.

When `[content] tx_folder` is configured inside `node.data_dir`, the transaction
folder routes use the same validation and result statuses as `anvil txfolder`:

- `PUT /admin/tx/{txid}` writes a binary transaction body.
- `POST /admin/tx` writes `{"txs":["hex",...]}` (up to 1,000 transactions and
  64 MiB decoded).
- `GET /admin/tx/{txid}` reports `exists`, `size`, and `verified`.
- `GET /admin/tx?after=<txid>&limit=N` lists checked files in name order (up to
  1,000 entries).

Only one PUT or POST is admitted node-wide. Another write receives 429
`tx write in progress` with `Retry-After: 5`. For a request authenticated with
the operator token, the slot is taken before the body is read.

PUT carries raw bytes and holds its body, up to the configured per-file limit,
while validating the transaction. POST decodes one hex string at a time, but the
JSON decoder holds each whole hex string, and a copy of it, before decoding it.
One POST can therefore hold about 320 MiB at its peak, when it carries a single
64 MiB transaction. Send large transactions with PUT, and size the node's memory
for the largest write you expect.

Over BRC-31, `PUT /admin/tx/{txid}` and `POST /admin/tx` accept request bodies
up to 32 MiB. Signed bodies are retained in several copies during verification,
so larger transactions or batches must use the operator token or
`anvil txfolder add`.

POST and `anvil txfolder add` derive transaction IDs from the raw bytes and can
return `written`, `exists`, `repaired`, `invalid`, `too_large`, or `no_space`.
An oversize input has an empty `txid`. PUT accepts an explicit transaction ID
and can return `written`, `exists`, `repaired`, `invalid`, `mismatch`, or
`no_space`; `mismatch` and an invalid path transaction ID are PUT-only results.
An unset folder, or a folder outside the data directory, returns 409 without
disclosing its path.

Write authorization is checked again after the body and between batch items. A
revoked caller receives 403 with the already processed `results`; at most the
item already in progress completes after the revocation snapshot is published.

These root-owned operations remain CLI-only:

- `anvil upgrade` and `anvil upgrade auto on|off|run`
- `anvil identity export|import`
- `anvil deploy`
- `anvil overlay-migrate` and `anvil prune-ads` while the daemon is stopped
- root-only settings keys
- `anvil release` maintainer commands
