# Admin API

The admin API mirrors operations that the unprivileged node process can safely
perform. When the node has a wallet, `/admin/` routes accept either BRC-31
mutual authentication with an identity in `api.operator_keys`, or the node
operator token. A node without a wallet accepts only the operator token.

Use either exact token form:

```text
X-Anvil-Auth: <token>
Authorization: Bearer <token>
```

Missing credentials return 401. A valid BRC-31 identity not in
`api.operator_keys` returns 403. `OPTIONS` answers the browser preflight for
every admin method, as the other BRC-31 routes do.

For example, read node status with a token printed by `anvil token`:

```sh
curl -H "X-Anvil-Auth: $ANVIL_TOKEN" http://127.0.0.1:9333/admin/node
```

The route responses never include private keys, the operator token, or provider
API keys.

## Routes

All routes can also return 401 or 403 as described above. `—` means the
handler does not read a request body; `ignored` means the handler reads and
discards it. JSON bodies other than transaction
writes are limited to 1 MiB. The `CLI equivalent` column names the matching
operation; it is not a request syntax.

| Method and path | Request body | Success status and response fields | Error statuses | CLI equivalent |
|---|---|---|---|---|
| `GET /admin/node` | — | 200: `version`, `mode`, `name`, `operator_keys`, `restart_pending`, `peers`, `recent_connections`, `peer_classes`, `operator_auth`, `warnings`, aggregate `withheld_sends`, optional `identity_key` and `restart_needed_keys` | — | `anvil info --json` |
| `GET /admin/settings` | — | 200: setting entries with `key`, redacted `value`, `source`, `root_only`, `applies` | 500, 503 | `sudo anvil config show` |
| `PATCH /admin/settings` | `{"set":{"key":value},"unset":["key"]}` | 200: changed setting entries | 400, 413, 503 | `anvil config set` / `anvil config unset` |
| `POST /admin/restart` | ignored, at most 1 MiB | 202: `status`, `restart_pending` | 400, 413 | restart the service |
| `GET /admin/adverts` | — | 200 with this identity's local SHIP and SLAP records, including prior domains. When withdrawals are tracked, returns `{adverts, withdrawals}` with their shared poster status. | 503 with `{adverts, journal}` when the journal is blocked. | `anvil advert list [--json]` |
| `POST /admin/adverts/revoke` | `stale` or `outpoints`, optionally `dry_run`. A direct loopback caller can send `identity_bundle` and `passphrase` with `all` or `outpoints`. | 200 with `txid`, `revoked`, and `fee_satoshis`. Dry run returns `selection` and an estimated `fee_satoshis`. 202 returns `{"status":"pending","txid":"…"}`. | 400, 403, 404, 409, 422, 503. See [advertisement error codes](../API_REFERENCE.md#ship-and-slap-advertisements). | `anvil advert revoke (--stale \| --outpoint TXID.VOUT ...) [--dry-run]` or `anvil advert revoke --identity-bundle FILE (--all \| --outpoint TXID.VOUT ...) [--dry-run]` |
| `GET /admin/topics` | — | 200: `active`, `boot_refused`, `on_disk`, `restart_required`; entries include `file`, `manager`, `service`, and exact-byte SHA-256 `fingerprint`; `storage` lists each loaded declared topic's `topic`, `counted`, `outputs`, `bytes` (BEEF bytes), `charged_bytes` (BEEF bytes plus the per-output allowance the quota counts, for outputs stored by v3.10.2 or later), `legacy_outputs` (stored outputs counted without the allowance because they predate it), `quota_bytes` and `used_percent` (measured on `charged_bytes`, which is an upper bound on the disk the topic uses, not a measure of it) | 503 | `sudo anvil topic list --json` |
| `PUT /admin/topics/{manager}` | raw declaration JSON; 64 KiB | 200: `fingerprint`, `restart_required` | 400 with stable `code`, fixed `message`, and grammar-only `location` when available; 413, 503 | `sudo anvil topic add FILE` |
| `DELETE /admin/topics/{manager}` | ignored, at most 1 MiB | 200: `restart_required` | 400, 413, 503 | `sudo anvil topic remove MANAGER` |
| `GET /admin/sites` | — | 200: entries with `kind`, `value`, `source`, `pin`, `resolved_outpoint`, `resolution_status` | 500 | `anvil gateway site list --json` |
| `GET /admin/sites/{entry}/dns` | — | 200: `domain`, `a`, `aaaa`, `txt`, `self_ips`, `includes_self`, `checked_at`, `cached`, `error` | 400 `site_invalid` or `site_not_domain`, 404 `site_unknown`, 500 | `anvil gateway site dns ENTRY [--json] [--fresh]` |
| `POST /admin/sites` | `{"entry":"domain-or-origin"}`, `{"kind":"domain","value":"..."}` or `{"kind":"origin","value":"..."}`; 1 MiB | 201: `kind`, `value`, `source` | 400, 409, 413, 503 | `anvil gateway site add` |
| `DELETE /admin/sites/{entry}` | ignored, at most 1 MiB | 200: `removed` | 400, 404, 409, 413, 500 | `anvil gateway site remove` |
| `PUT /admin/sites/{entry}/pin` | exactly one of `{"seq":N}` or `{"outpoint":"TXID_VOUT"}` | 200: pin entry | 400, 404, 413, 503 | `anvil gateway site pin` |
| `DELETE /admin/sites/{entry}/pin` | ignored, at most 1 MiB | 200: `unpinned` | 400, 413, 503 | `anvil gateway site unpin` |
| `GET /admin/peers` | — | 200: `mode`, `seeds`, `allowed_peers`, `named_peers`, `header_fallback_peers`, `applies` | 503 | `anvil gateway peer list --json` |
| `POST /admin/peers` | `{"pubkey":"...","mesh_url":"wss://...","overlay_url":"https://..."}`; 1 MiB | 200: the peer response fields above | 400, 409, 413, 503 | `anvil gateway peer add` |
| `DELETE /admin/peers` | `{"pubkey":"..."}`; 1 MiB | 200: the peer response fields above | 400, 404, 409, 413, 503 | `anvil gateway peer remove` |
| `DELETE /admin/peers/{identity}` | ignored, at most 1 MiB | 200: the peer response fields above | 400, 404, 409, 413, 503 | `anvil gateway peer remove` |
| `GET /admin/upgrade` | — | 200: `desired`, `desired_reason`, `observed`, `observed_reason`, `effective_from_this_node`, `timer_installed`, and `unit_reason` with `unit_unrecognized` | 503 | `sudo anvil upgrade auto status --json` |
| `PATCH /admin/upgrade` | `{"enabled"?:bool,"delay_seconds"?:int}`; at least one field, delay 0 through 2,592,000 | 200: the same document as GET | 400; 409 `{"error","message","reason"?}` with `unit_unrecognized`, `unit_changed` or `unit_unchecked`; 413; 503 | `anvil upgrade auto on|off` |
| `POST /admin/alerts/test` | optional `{"targets":["webhook"\|"ping"\|"fail",...]}`; 1 MiB, no unknown fields; duplicates collapse; no body or empty `targets` means every set target except `fail` | 200: `{"results":[{"target","sent","error"?},...]}` in the order webhook, ping, fail; `error` is a fixed code, never raw text or a URL | 400 `ERR_ALERT_TEST_INVALID`; 409 `ERR_ALERT_TEST_NOT_CONFIGURED` or `ERR_ALERT_TEST_RESTART_PENDING`; 413; 429 `ERR_ALERT_TEST_RATE` with `Retry-After` | `anvil alerts test [-target webhook\|ping\|fail]` |
| `GET /admin/doctor` | — | 200: `healthy`, `checks`, `config_warnings`, `runtime_warnings` | — | `anvil doctor --no-fix --json` |
| `GET /admin/watch` | — | 200: `{"sites":[...]}` | — | `anvil watch status --json` |
| `POST /admin/watch/ack` | `{"name":"site.example","outpoint":"<txid>_<vout>"}` | 200: `{"acked":true,"durable":true|false}`, with `"already":true` on a repeat | 400 `ERR_WATCH_ACK_INVALID`, 404 `ERR_WATCH_UNKNOWN`, 409 `ERR_WATCH_ACK_STALE`, 500 `ERR_WATCH_STATE` | `anvil watch ack <name> <outpoint>` |
| `PUT /admin/tx/{txid}` | raw transaction bytes; `content.tx_folder_max_bytes` (100 MB by default), and 32 MiB over BRC-31 | 200: `txid`, `status` | 400, 409, 413, 429, 503 | `anvil txfolder add FILE` |
| `POST /admin/tx` | `{"txs":["hex",...]}`; 128 MiB + 64 KiB JSON body, 1,000 items and 64 MiB decoded total; 32 MiB over BRC-31 | 200: array of `txid`, `status`; 403 after revocation also includes processed `results` | 400, 409, 413, 429, 503 | `anvil txfolder add FILE...` |
| `GET /admin/tx/{txid}` | — | 200: `exists`, `size`, `verified` | 400, 409, 503 | `anvil txfolder check TXID` |
| `GET /admin/tx?after=TXID&limit=N` | — | 200: ordered array of `txid`, `exists`, `size`, `verified` | 400, 409, 503 | `anvil txfolder list` |
| `GET /admin/boxes` | optional `?pool=ID` | 200: `boxes` (each `id`, `kind`, `owner`, `mode`, `created_at`, `expires_at`, `revoked`, `expired`, `suspended`, `owner_suspended`), `suspended_owners` and `pool_bytes` (`bytes` every claim pool on the node holds, `cap` the node cap on them, `owner_cap` the per-owner cap); with `?pool=ID`, 200: `pool` (its owner, item count and bytes, never an item) | 404 `ERR_QUEUES_DISABLED`, 404 `ERR_POOL_NOT_FOUND` (with `?pool=`), 500 | `anvil box list --json` / `anvil box info -pool ID --json` |
| `POST /admin/boxes/suspend` | exactly one of `{"box":"ID"}`, `{"owner":"KEY"}` or `{"pool":"ID"}`; 1 MiB | 200: `status`, `box`, `owner`, `suspended`, and `pool` when a pool was named | 400, 404 `ERR_QUEUE_NOT_FOUND`, `ERR_POOL_NOT_FOUND` or `ERR_QUEUES_DISABLED`, 413, 500 | `anvil box suspend -box ID` / `-owner KEY` / `-pool ID` |
| `POST /admin/boxes/resume` | exactly one of `{"box":"ID"}`, `{"owner":"KEY"}` or `{"pool":"ID"}`; 1 MiB | 200: `status`, `box`, `owner`, `suspended`, and `pool` when a pool was named | 400, 404 `ERR_QUEUE_NOT_FOUND`, `ERR_POOL_NOT_FOUND` or `ERR_QUEUES_DISABLED`, 413, 500 | `anvil box resume -box ID` / `-owner KEY` / `-pool ID` |
| `GET /admin/push` | — | 200: `devices` (each `owner`, `deviceId`, `platform`, `scope`, `createdAt`, `lastUsed`, `endpointOrigin`, `orphan`; never the endpoint or a key), `count`, `orphans`. A device is `orphan` when its scope is a capability queue that is revoked, expired or gone | 404 `ERR_PUSH_DISABLED` | `anvil push list --json` |
| `POST /admin/push/remove` | exactly one of `{"owner":"KEY","deviceId":"ID"}` or `{"orphans":true}`; 1 MiB | 200: `status`, `removed` | 400, 404 `ERR_PUSH_DISABLED` or `ERR_DEVICE_NOT_FOUND`, 413, 500 | `anvil push remove -owner KEY -device ID` / `-orphans` |
| `GET /admin/storage` | — | 200: storage settings (including `price_per_gb_month_sats`), `used`, `reserved`, `free_disk`, `file_count`, `pending_adverts`, and `listing`: `true` when this node will mint a UHRP advert for each file: it lists its files, decided at boot by the [listing rule](storage.md#listing-files), and has a node wallet, the overlay and an HTTPS `node.public_url` | — | `anvil storage status --json` |
| `GET /admin/storage/files` | — | 200: `files`, `truncated`; each file has object ID, UHRP URL, size, type, expiry, uploader and creation time | 404 `ERR_STORAGE_DISABLED`, 500 `ERR_LIST` | `anvil storage files --json` |
| `POST /admin/storage/upload` | `{"fileSize":bytes,"retentionPeriod":minutes,"sha256":"hex"}`; 4 KiB | 200: canonical upload URL answer | 400, 403 `ERR_HASH_BLOCKED`, 404, 500, 503, 507 | `anvil storage put FILE --retention MINUTES` |
| `POST /admin/storage/delete` | `{"target":"objectID-or-uhrp-url"}`; 4 KiB | 200: `status`, `objectID`; the durable takedown may resume after restart | 400, 404, 500 | `anvil storage delete TARGET` |
| `GET /admin/storage/blocklist` | — | 200: sorted `hashes` | 404 `ERR_STORAGE_DISABLED` | `anvil storage blocklist` |
| `POST /admin/storage/blocklist` | `{"sha256":"hex","delete":bool}`; 4 KiB | 200: `status`, `sha256`, count `deleted` | 400 `ERR_INVALID_HASH`, 404, 500, 503 `ERR_BLOCKLIST_UNAVAILABLE` while the blocklist file failed to load at boot (fix or remove the file and restart) | `anvil storage block HASH [--delete]` |
| `DELETE /admin/storage/blocklist/{sha256}` | — | 200: `status` | 400, 404, 500, 503 `ERR_BLOCKLIST_UNAVAILABLE` | `anvil storage unblock HASH` |
| `POST /admin/wallet/withdraw` | exactly one of `{"address":"..."}` or `{"public_key":"..."}`; 1 MiB | 200: `txid`, `satoshis`, `fee_satoshis`, `destination`, `source`, and `destination_derivation` for a public-key withdrawal | 400 `withdrawal could not be completed`, 413, 503 `wallet unavailable` | `anvil wallet withdraw -address ADDR` / `-public-key KEY` |
| `POST /admin/wallet/deposit` (v3.10.2+) | BRC-100 `InternalizeActionArgs` with numeric Atomic BEEF byte array and BRC-29 wallet-payment outputs; 4,194,304 decoded bytes, 20 MiB JSON | 200 with `txid`, `satoshis`, `default_balance` | 400, 409, 413, 422, 503 with [fixed deposit errors](../API_REFERENCE.md#post-adminwalletdeposit); 404 on older nodes | `anvil wallet deposit -file args.json [-json]` |
| `GET /admin/topic-rules` | — | 200: `rules` (up to 1000; each `topic`, `signer`, `source` `learned` or `operator`, `expires_at_ms` when the pin lapses (absent for a permanent pin), `model`, `price_sats`, `declared`), `total` | 503 `topic rules unavailable` | `anvil topic-rule list` |
| `PUT /admin/topic-rules` | `{"topic":"...","signer":"<33-byte pubkey hex>"}`; 1 MiB | 200: `rule`. The rule becomes that signer's newest stored public envelope on the topic (scan bounded at 10,000), or none until the signer posts | 400 `invalid topic rule`, 503 | `anvil topic-rule set TOPIC SIGNER` |
| `DELETE /admin/topic-rules?topic=T` | — | 200: `cleared`, `declared` (true when the config names the topic, which re-applies at the next boot) | 400 `topic is required`, 503 | `anvil topic-rule clear TOPIC` |
| `GET /admin/ohttp` | — | 200: `enabled`, `current_key_id`, `previous_key_id`, `grace_end`; key IDs only | — | `sudo anvil ohttp status` |
| `POST /admin/ohttp/rotate` | ignored, at most 1 MiB | 200: the same document as GET | 404 `ERR_OHTTP_DISABLED`, 500 `ERR_OHTTP_ROTATION_FAILED` | `sudo anvil ohttp rotate` |
| `GET /admin/channels` | `?after=ID&limit=N` | 200: `channels`, `next`, `total` | 404 `ERR_CHANNELS_DISABLED` | `anvil channels list` |
| `GET /admin/channels/{id}` | — | 200: one channel's metadata | 404 `unknown-channel` or `ERR_CHANNELS_DISABLED` | `anvil channels show ID` |
| `POST /admin/channels/{id}/close` | ignored | 200: `channelId`, `txid`, `state` | 404, 409, 503 | `anvil channels close ID` |
| `POST /admin/channels/{id}/return` | ignored | 200: the channel | 404, 409, 503 | `anvil channels return ID` |
| `GET /admin/brc105/recovery` | — | 200: `records` (each `id`, `txid`, `outputIndex`, `live`, `readable`), `total` | 404 `ERR_BRC105_DISABLED`, 500 `ERR_BRC105_RECOVERY_LIST` | `anvil brc105 recovery list` |
| `DELETE /admin/brc105/recovery/{id}` | — | 200: `id`, `deleted` | 400 `ERR_BRC105_RECOVERY_ID`, 404 `ERR_BRC105_RECOVERY_UNKNOWN` or `ERR_BRC105_DISABLED`, 409 `ERR_BRC105_RECOVERY_LIVE`, 500 `ERR_BRC105_RECOVERY_DELETE` | `anvil brc105 recovery delete ID` |
| `POST /admin/storage/pull` | `{"sourceURL":"https://...","sha256":"hex","retentionPeriod":minutes}`; 4 KiB | 200: `status`, `objectID`, `uhrpUrl`, `size` | 400, 403 `ERR_HASH_BLOCKED`, 404, 500, 502, 503, 507 | `anvil storage pull URL --sha256 HASH --retention MINUTES` |

### Declared topic advertisements

Anvil keeps existing SHIP and SLAP advertisements for declared topics whose
declarations stop loading. This preserves discovery and gives the operator a
chance to repair the declaration. `anvil doctor` and `GET /admin/doctor` report
the topic and its refusal code. If Anvil cannot read the retention record, it
pauses automatic withdrawals and reports `advert_retention_unavailable`. On
an existing overlay with a missing record, Anvil recovers names from the
node's local SHIP and SLAP records.

Use `sudo anvil topic remove MANAGER` or `DELETE /admin/topics/{manager}` to
withdraw a declared topic's advertisements. The next advertisement pass
withdraws its SHIP advertisement and any SLAP advertisement that Anvil can
associate with the declaration. If all evidence of a manager-to-service
association is lost, the unidentified SLAP advert remains retained.

### Wallet deposit retries

Retry with the same transaction, selected outputs and remittances. Anvil
checks the selection against its durable deposit record and looks for the
matching payment outputs across baskets for the current wallet identity. If
the action is still successful and the rows match, Anvil sums the selected
outputs, including spent ones, and returns their amount and the current default
balance. A failed or aborted action returns 422 `ERR_DEPOSIT_REJECTED`.
A changed selection, missing or inconsistent wallet rows, or outputs converted
to basket insertions return 409 `ERR_DEPOSIT_CONFLICT`. A corrupt recorded
amount or unresolved broadcast returns 503 `ERR_DEPOSIT_UNAVAILABLE`.

Anvil retains the latest 4,096 deposit records. A recorded txid never runs
wallet internalization again. Without a record, Anvil runs the fresh deposit
only if all selected outpoints are absent from the current wallet. An existing
selected outpoint returns 409.

A 409 can also mean the payment is already credited without a record: when the
wallet commits the import but the record write then fails, the request answers
503 and every retry answers 409. Check the wallet balance before acting on a
409. Repeating the import is never safe.

After deliberately resetting the wallet database, confirm that every selected
output is unspent on chain before any retry, with or without a record. Use
`GET /tx/{txid}/{vout}/spent` on the node or an explorer, and act only on
`"status":"unspent"`. A `"status":"unknown"` answer, a 404 or a 429 means stop
and check again later. Then stop the node, remove the txid's entry from
`<data_dir>/wallet/wallet-deposits.json`, start the node and retry the deposit.
A file that is no longer valid JSON makes every deposit answer 503.

If a deposit's parent is later double-spent, storage does not automatically
replace an advert it already built on that deposit.

### Site DNS

For a pending revoke, repeat the same selection to resume the signed
transaction. The node also resumes it on startup. Supply bundles only over
a direct IPv4 or IPv6 loopback connection. The route refuses either bundle
field if `api.trust_proxy` is enabled or any of `X-Forwarded-For`,
`X-Real-IP`, `Forwarded`, or `X-Forwarded-Host` is present.

Stale selection and listing compare URLs with the same scheme, ignoring
host case, the default port, and a root slash. Stale selection requires a
configured `node.public_url`.

#### Recovering advertisement revocations

The shared posting journal keeps the withdrawal's wallet reference, signed
transaction, chain outcome, local admission and tracker acknowledgements
in one entry. A withdrawal is admitted locally and delivered only once it has
settled, so a 202 gives the durable txid while settlement, admission or
delivery is pending. A 200 confirms settlement, local admission and delivery.
Read `GET /admin/adverts` for the shared poster's chain status.

A 503 with “pending, repeat the same request” asks the operator to retry the
same selection without a txid. A 422 requires certainty that no signed
withdrawal was saved to the posting journal and that the wallet confirmed any
required abort. While abort confirmation is pending, the node keeps the wallet
reference and returns 503. A size refusal during recovery is not that
certainty: the node keeps the action and its reservation, returns 503, and
doctor reports `advert_recovery_too_large` until other operator withdrawals
finish and the same selection fits. A recovered withdrawal that the shared
16 MiB journal limit refuses is kept the same way, with reason
`advert_journal_full`; let other advert work finish and repeat.

A withdrawal that lost to a competing spend answers a repeat with 409
`ERR_ADVERT_WITHDRAWAL_LOST`. Startup and the ten-minute recovery skip it;
doctor reports `advert_withdrawal_lost` naming the output.

When the journal is blocked, GET and POST return 503 with `"journal":"blocked"`.
Restore a valid copy of `nodepost.json` in the data directory containing the
outstanding entries. Startup checks the exact wallet reference before it can
resume signing recovery or release a confirmed abort.
Wallet startup can release provably unsigned actions during a blocked journal.

For a stuck withdrawal, use the doctor alarm and wait for settlement. See
[Pending node advertisements](#pending-node-advertisements) for the alarm, and
[Stuck advert recovery](#stuck-advert-recovery) for the offline replacement. It
supports any input count, multi-input withdrawals included: the replacement
spends the complete input set.

## Site DNS

`GET /admin/sites/{entry}/dns` looks up a configured domain using the node's resolver.
`a` and `aaaa` list the domain's addresses, and `txt` lists TXT records at
`_ordfs.<domain>`. `self_ips` combines `gateway.api_ips` with the host's
global-unicast, non-private interface addresses. `includes_self` is true when
any returned address matches a node IP. `checked_at` is the check time in
RFC 3339 UTC. The in-memory cache lasts 60 seconds per domain. Use `?fresh=1`
or CLI `--fresh` to bypass it once per domain per 10 seconds. A cache hit,
including a rate-limited refresh, reports `cached: true`. The route is
operator-only on the public API. A local side-car can call it with the
`admin_read` grant. The CLI contacts the running node using the operator
token, and `--json` prints the response body.

DNS outcomes use HTTP 200. The `error` field is empty on success or contains
`nxdomain` (the resolver reported a missing name or record), `timeout`,
`refused`, `servfail`, `proxy_all`, `busy`, or `other`. The system resolver may group
unrecognized DNS failures under `other`. Results from a successful lookup
are included when the other lookup fails. If both fail, the address lookup
error takes precedence. With `net.proxy_mode = "all"`, `error` is `proxy_all`
and all four lists are empty. A malformed entry returns `site_invalid`, an IP
or outpoint returns `site_not_domain`, and an unconfigured domain returns
`site_unknown`. A site file read failure returns 500.

`busy` means 1,024 other domains were already being checked, or a cache slot
did not free within 15 seconds. Nothing was looked up, so ask again. A request
that is cancelled before its check ends returns at once, with `other` (or
`timeout` if its deadline passed), while the check finishes for the other
requests waiting on it.

For transaction reads, `limit` is 0 through 1,000 (0 selects 1,000). `after`
must be a transaction ID. A transaction folder that is unset or not writable by
the node returns 409 without disclosing its path.

The box routes read box metadata only, never a message. Suspending a box or an
owner refuses new sends with the same answer as an unknown box; stored messages
stay until their TTL and the owner can still list and acknowledge them. A
suspended owner can't create queues. Suspending an owner needs no existing box,
so an operator can suspend an identity before it creates one. `anvil box` calls
these routes on the local node with the operator token, so the daemon must be
running.

**Topic rule pins.** A topic's rule-setter is one stored record per topic, and it survives restarts. A pin formed by a durable envelope, or set by the operator, is permanent and lasts until an operator clears it, even after its envelopes are deleted. A pin formed only by ephemeral envelopes carries `expires_at_ms`. Each later envelope from the pinned signer, received after the pin formed, moves it to that envelope's own expiry if later, whatever its signed timestamp; a durable one from the signer makes it permanent. Once a pin lapses the topic is unclaimed and the sweep deletes the record. Every stored pin counts toward `max_durable_store_mb`. At most 10,000 expiring pins are stored at once (lapsed ones count until swept); at the cap a new ephemeral-only claim forms no pin, the node logs a warning, and the operator health check `topic_rule_pin_cap` warns. Existing, durable and operator pins are unaffected, but a later durable rule envelope from anyone can claim that topic, so use `set` to hold one for sure. Expiry follows the wall clock and runs while the node is down; a forward clock step lapses pins early. `set` writes a permanent operator pin; the signer's rule then updates from either kind of envelope. `clear` deletes the one record and reports `cleared` false for a pin that already lapsed. `list` is in topic order, one line per topic, at most 1,000 pins, with the total. The CLI prints topics quoted. Removing a `topic_rule_signers` entry leaves its operator pin until `anvil topic-rule clear`; entries still in config are re-applied at boot. After a clear, a new rule-bearing public envelope (or a `set`) pins the topic; an exact replay of a durable envelope the node already stores is a duplicate and does not pin, so use `set`, not `clear`, to hand a topic over. `set` scans for the signer's newest stored rule first and then commits the pin in one write, so readers keep the old rule until then; a scan error is returned and nothing changes. A pin that cannot be read or written makes the node answer 503 `ERR_TOPIC_RULE_UNAVAILABLE` (retryable) for that topic's ingest and paid reads. A stored pin that cannot be decoded answers paid reads with the same 503 until an operator sets or clears the topic's pin; `set` and `clear` still work on it. Any other storage fault while ingesting an envelope (`POST /data`, `POST /node/publish`) answers 503 `ERR_STORE_UNAVAILABLE` with `Retry-After: 1`; nothing was stored. Anonymous topic discovery shows a pinned signer only once that signer has a stored public envelope on the topic. The first claimer is per node, in that node's receive order. On the first v3.9.2 boot, a topic claimed under v3.9.1 only by ephemeral envelopes is unclaimed until its app posts again; use `set` first if it matters. After an upgrade, run `anvil topic-rule list` and check each topic's rule-setter; set or clear any you do not recognise.

## Settings and timing

`PATCH /admin/settings` writes only the data-directory overlay. The API swaps
`api.operator_keys` at once. `anvil config set` and `anvil config unset` are
observed by the daemon within five seconds. The API refuses an empty
`api.operator_keys` list; the CLI can clear it. Other settings report that they
apply on restart.

The five-second operator-key poll identifies an overlay by its bounded
contents, so a same-size, same-time rewrite takes effect on the next poll. An
overlay over 1 MiB keeps the last good keys and reports one runtime warning
until the file is corrected.

For automation, these CLI reads have stable machine output:

- `anvil gateway site list --json`
- `anvil gateway peer list --json`
- `anvil doctor --no-fix --json`

`GET /admin/node` and `anvil info --json` both report the identity key, aggregate
`withheld_sends` snapshot, and `restart_needed_keys` when present. The text output
of `anvil info` also shows these keys. If the daemon is offline, `anvil info`
still prints its file-derived identity fields and omits the runtime snapshot.

`restart_pending` means a restart is underway. `restart_needed_keys` lists
settings saved and waiting for a restart. It contains sorted key names only,
omitting settings that apply immediately or already match their boot values.
The daemon compares the base TOML with the settings overlay applied against its
boot configuration. A restart with the saved configuration clears the list.
Saving a key back to its boot value removes it, and an empty list is omitted.

`GET /admin/doctor` is a superset of
`anvil doctor --no-fix --json`. The route's `config_warnings` are the warnings
of the configuration the daemon loaded when it started; the CLI's `warnings` are
those of the configuration on disk now. They match exactly while the configuration
is unchanged since the daemon started. After a live edit, `runtime_warnings`
reports a rejected settings generation, and a restart brings the two back in line.
`runtime_warnings` holds daemon-only findings. The route also includes `healthy`
and `checks`.

Rows that need root, such as `systemd.service_active`, `process.orphan`,
`config.file_secret` and the automatic-update unit rows, come from the root
observation: root's `anvil_doctor_observe.timer` writes this node's file every
15 minutes, and the route uses it while it is at most 45 minutes old. Without a
fresh, root-owned file those rows read `root-only`, as before. The
`doctor.root_observation` row reports the file: `ok` with `age_seconds`, or
`warn` with `reason` `root_observation_stale` or `root_observation_untrusted`;
it is absent when no file exists. A scoped side-car call never sees these rows.
`ops.root_observation = false` makes the timer remove this node's file at its
next run, so the rows read `root-only` again; see [settings](settings.md#v3102-root-observation-key) and the
[API reference](../API_REFERENCE.md) for the file's checks and row list.
The settings self-restart (`node.settings_restart_hour`) does not wait on these
rows or on `doctor.root_observation`: they are box conditions a restart neither
causes nor cures, and the snapshot can be up to 15 minutes old. They still reach
the alert webhook. `binary.version_match` compares the installed binary with the
version the node's own daemon reports on its local `/status`; the row is
`skipped` when the daemon does not answer, when its `/status` is priced,
rate-limited or served over TLS only on `node.api_listen`, when its overlay
configuration is invalid, or when the node's config did not load as written.
Only a listener the node's own user runs is asked.

While `ops.alert_webhook_url` is set, the doctor report also carries the
`ops.alert_webhook` row: `state` is `ok` or `failing`, and a failing row (status
`warn`) names only a fixed `last_error` code, never a URL. It is for the
operator: a scoped app call doesn't see it. The webhook POSTs
`{"node","row","status","summary","at"}` when a row changes between `ok`, `warn`
and `fail`, at most once per row per 15 minutes. The row, the body and the rate
limit are described in [settings](settings.md#v3102-alert-key-ops).

Public GASP listing uses the public-origin index and does not scan protected
records.
`withheld_sends` counts per-item privacy refusals only. It does not count items
that a public index never contains or family-level refusals made before items
are loaded.

### Applying waiting settings at a set hour

`node.settings_restart_hour` is an integer 0 through 23, a UTC hour; unset
(the default) is off, and `0` is midnight UTC. It is an ordinary setting: it
is listed by `GET /admin/settings` (unset reads `value: null`, `source:
"default"`), changed with `PATCH /admin/settings`, `anvil config set|unset` or
`--set` at install, and it applies live (`applies: "now"`): the daemon takes a
change within seconds, it never needs a restart, and it never appears in
`restart_needed_keys`. A value outside 0 through 23 is refused with the fixed
message `node.settings_restart_hour must be a whole number from 0 to 23 (UTC
hour)`.

With an hour set, the node checks once a minute. In that UTC hour it restarts
its daemon through the same path as `POST /admin/restart`, at most once per UTC
day, when all of these hold:

- `restart_needed_keys` is not empty;
- `GET /admin/doctor` has no row with status `fail`, not counting the
  root-observed rows and `doctor.root_observation` (warnings never block; a
  failing row is treated as something a restart does not fix, so the settings
  keep waiting and the row stays visible, and the check is not repeated for
  five minutes after a failure);
- the daemon has been running for an hour or more, and no self-restart ran in
  the last hour;
- no `anvil upgrade` (manual or scheduled) holds the upgrade lock;
- no restart is already under way.

The saved configuration is read as at any start, and a configuration that no
longer loads leaves `restart_needed_keys` empty, so the node never restarts
into one. The day's record is a small `self_restart.json` in the data
directory, so a restarted daemon knows today's restart is done. If it cannot be
written the node does not restart.

The restart is the daemon only: the node runs unprivileged and never reboots
the machine. The operating-system update timer keeps its own reboot role. One
hour per server can drive both the OS update timer and this setting. If the OS
reboots in that hour, the node comes up with the waiting settings applied (the
list is empty) and the daemon has just started, so its own restart is skipped.

`restart_scheduled_at` on `GET /admin/node` and `anvil info --json` (RFC 3339,
UTC) appears only while a self-restart is due: the hour is set and
`restart_needed_keys` is not empty. While the hour is under way it is that
hour's start; after today's self-restart, or once the hour has passed, it is the
same hour tomorrow. It is absent otherwise, and never on the public `/status`.
`anvil doctor` and `GET /admin/doctor` carry it as the optional
`config.restart_scheduled` row (`due_at`), present only while due. The field
says a restart is due, not that it will run: the checks above can still skip
it, for example when the daemon started less than an hour ago or a doctor row is
failing. The next attempt is then the same hour the next day. A client that
keeps its own "restart now" fallback can keep it: both paths are safe together,
because a restart already under way stops the scheduled one.

The self-restart runs only on Linux, where the upgrade-lock check reads
`/proc/locks`. On any other system the node never restarts itself, and waiting
settings wait for a manual restart.

## Watched site versions

Both watch routes require operator authentication. `GET /admin/watch` returns
a `sites` array of version rows.

```json
{
  "sites": [
    {
      "name": "site.example",
      "origin": "<origin outpoint>",
      "latest": "<latest content outpoint>",
      "seq": 1,
      "acked": "<acknowledged content outpoint>",
      "unacked": ["<latest content outpoint>"],
      "epoch": 1,
      "state": "new_version",
      "code": "",
      "last_pass": "2026-12-31T16:00:00Z",
      "complete": true,
      "gateways": []
    }
  ]
}
```

`state` is one of `baseline`, `acked`, `new_version`, `expired`, `reset` or
`unavailable`. `code` matches the doctor's `watch.site_version` row. See the
[code meanings](settings.md#v3110-site-watch-settings). `last_pass` is the UTC
start time of the last reported pass, or `null` before the first pass.
`complete` is false before the first pass and after an incomplete one.
`gateways` is an empty array. With no configured watches, the response is
`{"sites":[]}`, and a valid acknowledgement request returns `ERR_WATCH_UNKNOWN`.

| Ack response | Meaning |
| --- | --- |
| 400 `ERR_WATCH_ACK_INVALID` | Supply valid JSON with only nonempty `name` and `outpoint` strings. The route body limit is 4 KiB. Signed requests also have a transport limit before authentication. |
| 404 `ERR_WATCH_UNKNOWN` | The site has no configured version watch. |
| 409 `ERR_WATCH_ACK_STALE` | The outpoint differs from the latest observed one. Read status again before acknowledging. |
| 500 `ERR_WATCH_STATE` | The acknowledgement could not be saved. A failed write leaves the previous acknowledgement in effect. |

A repeat of the current acknowledgement includes `"already":true`. With
`"durable":false`, the acknowledgement took effect and the directory sync
could not confirm that it will survive a restart.

## Watching a peer that goes silent

`ops.watch_peers` lists mesh peer identity keys (compressed public keys, hex)
and `ops.peer_silence_after` (default `15m`, `2m` to `24h`) sets how long one may
go without a live mesh connection and without a frame before it counts as
silent. Both apply after a restart; see [Settings](settings.md#v3102-peer-silence-watch-keys).

`GET /admin/doctor` and `anvil doctor --report-json` then carry a
`mesh.peer_silence` row: `ok` while no watched peer is silent, `warn` while one
or more is, with `watched`, `silent` and (only on `warn`) `silent_peers`, the
silent peers' identity keys. This node's own key in the list is skipped and not counted, so the same list can go on every server; each other key must be a direct mesh peer of this node. A box that dies behind a half-open connection is seen only after the connection drops. With a list set and no mesh running the row is `skipped`. With `ops.watch_peers` empty (or holding only this node's key) the row is absent and
the answer is the same as before the setting existed. The row is on the
operator report only: a side-car scoped call and every public route leave it and
the watch list out. A node starts every watched peer's clock at its own start, so
a restart never raises the row within the limit.

## Automatic updates

The automatic-update scheduler stays installed whether the desired policy is
enabled or disabled. `PATCH /admin/upgrade` changes only this node's desired
policy. On a host with several nodes, the root scheduler uses the valid policy
with the newest `updated_at`; a timestamp tie is resolved by service name.
Root CLI `on` and `off` write one matching policy to every node on the host.

The browser switch never judges unit files itself; it reports root's
judgment. Every root command that checks units (deploy, `anvil upgrade` and
its migration, `anvil doctor`, `auto on`, `auto off`, and each scheduled run)
judges each node unit by the values systemd actually runs it with, as the
[install guide](install.md) describes, so a drop-in that changes nothing
relied on is accepted. Root records that judgment in the node's data
directory as a root-owned `updates.unit.json`: the outcome and a fixed reason,
the time, a fingerprint of the unit file and of each drop-in systemd reported,
and the drop-in directories it considered. The node checks that record and
that no unit file or drop-in has changed since. Otherwise `PATCH` answers 409
and writes nothing, and `GET` reports the same code in `desired_reason`:

- `unit_unrecognized`: root does not recognize the unit. `reason` (and
  `unit_reason` in `GET`) names the value that differs, such as `User`, and
  `anvil doctor` explains it. The root scheduler ignores that node's policy.
- `unit_changed`: a unit file or drop-in changed after root's last check. Run
  `sudo anvil doctor` so root checks the unit again.
- `unit_unchecked`: root has no recorded check for this node. Run
  `sudo anvil doctor`.

The record shapes only these answers. Root never reads it back: each root
command judges the unit from systemd again, so a changed record can affect
nothing but this node's own API answers.

`timer_installed` is the same in `GET` and in `sudo anvil upgrade auto status
--json`: both scheduler unit files are this release's and the timer is
enabled. `anvil doctor` also checks what systemd reports for them.

`GET /admin/upgrade` and `sudo anvil upgrade auto status --json` include `advice`
when the observation shows a newer release and the root install state is
unreadable or records an unfinished installation. The value is
`run: sudo anvil upgrade`.

`desired` is null with a fixed `desired_reason` when this node's policy is
missing, unsafe, or invalid. `observed` is null with an
`observed_reason` when no readable root observation exists. Otherwise the
observation reports the effective policy and source service, a fixed outcome,
the running version, and the latest version when known. Error details remain
in the root service journal.

## Transaction folder writes

When `[content] tx_folder` is configured inside `node.data_dir`, the transaction
folder routes use the same validation and result statuses as `anvil txfolder`.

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
up to 32 MiB. Signed bodies are held in several copies during verification, so
larger transactions or batches must use the operator token or
`anvil txfolder add`.

POST and `anvil txfolder add` derive transaction IDs from the raw bytes and can
return `written`, `exists`, `repaired`, `invalid`, `too_large`, or `no_space`.
An oversize input has an empty `txid`. PUT accepts an explicit transaction ID
and can return `written`, `exists`, `repaired`, `invalid`, `mismatch`, or
`no_space`; `mismatch` and an invalid path transaction ID are PUT-only results.

Write authorization is checked again after the body and between batch items. A
revoked caller receives 403 with the already processed `results`; at most the
item already in progress completes after the revocation snapshot is published.

## CLI-only operations

These root-owned operations remain CLI-only:

- `anvil upgrade` and `anvil upgrade auto run`
- `anvil identity export|import`
- `anvil deploy`
- `anvil overlay-migrate` and `anvil prune-ads` while the daemon is stopped
- root-only settings keys
- `anvil release` maintainer commands

## Local credential safety (v3.10.2+)

The operator commands that call the running node (`anvil wallet`, `anvil box`,
`anvil channels`, `anvil sidecar`, `anvil info`, `anvil doctor`, `anvil gateway
site scope`) send the operator token to the node's `node.api_listen` port. While
the node is down, another user on the host could start a listener on that
port and read the token. Before the first byte of a request, each command now
looks up which user owns the accepting end of the connection, from the
kernel's socket table, and refuses one the node's user did not run:

- accepted: root, the user running the command, and the owner of
  `node.data_dir` (the user the node runs as);
- refused: anyone else. The command prints `the listener on the node's API
  port is not run by the node's user, so nothing was sent and the operator
  token was not given to it`, and exits 1. The request is never written.
- A connection the listener has not yet accepted has no owner in the socket
  table. The command polls for the accept within a budget of about 2 seconds
  (the last pause is cut to the time left, and a read that ends after the budget
  is not used; a table read already in progress can run a little past it), then
  refuses with the same message. A scan whose read finishes after the budget
  refuses whatever it read (fail closed), so an unusually slow socket-table read
  refuses the CLI's token on loopback too. A node too busy to accept within that budget
  (for example at its file-descriptor limit) is refused the same way; run the
  command again once the node recovers.
- `ANVIL_CLI_TRUSTED_LISTENER_UIDS` (comma-separated user ids, read from the
  command's environment, never from a config file) adds accepted users. Use it
  only where the node's socket owner is not the data directory's owner, such as
  a container whose user ids are remapped, or a hand-made install whose
  top-level `node.data_dir` is owned by root while the daemon runs as another
  user (`sudo anvil wallet` then refuses the real node until the daemon's user
  id is listed). `sudo` removes most environment variables, so pass it
  explicitly: `sudo ANVIL_CLI_TRUSTED_LISTENER_UIDS=998 anvil wallet`, or use
  `sudo -E` where the sudoers policy allows keeping the environment. A node
  made by `anvil deploy` owns its data directory and needs none of this.
- A node bound to a private or link-local address (not loopback) must be
  served by this host. When the socket tables hold no row for the connection,
  the address belongs to another machine, and the command exits 1 with `the
  node's configured address is not served from this host, so nothing was sent
  and the operator token was not given to it`.
- On a loopback address the check fails open: where Linux's `/proc/net/tcp`
  tables cannot be read, or hold no row for the connection, the command sends
  as before, because an attacker cannot switch the tables off and a host the
  check cannot read must keep working. On a host without those tables (macOS)
  the owner cannot be read and every command behaves as before.

`anvil wallet` also reaches the node at the host `node.api_listen` names. A
wildcard or empty host (`0.0.0.0`, `::`, `:9333`) is still `127.0.0.1`; a node
bound to one address (`10.1.2.3:9333`, `[::1]:9333`) is reached at that
address, over loopback, private or link-local space only. A node bound to a
public address is not reached by the CLI, as before.

`anvil wallet send` treats a 200 answer that lacks a `txid` or a `status`, or
that is not a JSON object, as an unknown outcome: it prints nothing as a result,
exits 1, and says `outcome unknown: check anvil wallet outputs before sending
again`. This holds with `--json` too. A 5xx answer, a reset after the request
was written and an oversize answer give the same warning.

`anvil deploy` changes data directory ownership with its own walk instead of
`chown -R`. It never follows a symlink, and it leaves a file that has more than
one hard link as it is, because another link may lead outside the node's
directory. Each such file is named on standard error (at most ten) so you can
check where its other links lead, then change its owner by hand. The guided
install (`deploy --guided`, which `install.sh` runs) prints the same warnings
after a successful install. A clean data directory gets the same owner and
group as before. One walk may take at most `--ownership-timeout` (default
`30m`). Past it, deploy stops with `set data directory ownership: time limit
reached` and leaves `node-<x>.ownership-pending` beside the node's config. The
next `anvil deploy` sees the marker, does not rewrite the config, walks the
data directory again (files already given are skipped) and removes the marker
when the walk finishes; give it a longer `--ownership-timeout` if the tree is
very large. If you fix the ownership by hand instead, delete the
`node-<x>.ownership-pending` marker too: while it exists the next `anvil deploy`
(and an `install.sh` re-run) still walks the data directory again and restarts
the node.

## Automatic advertisement funding

The node mints SHIP/SLAP advertisements from one wallet coin. Anvil verifies
the coin's mining proof against local headers and gets a fresh spend answer
from every configured provider. The coin must be free of wallet reservations
and pending advertisement actions. When an eligible credited coin is waiting
for its first confirmation, `federation.advert_url` warns with
`advert_funding_unconfirmed`. Wait for the next block. Otherwise the funding
warning is `advert_no_verified_funding`. Fund the node with a mined coin.

The spend answer is asked when the coin is chosen, again before the mint is
submitted, before each broadcast and when the node admits the signed advert
locally for delivery (not on each later send to a tracker). A provider in a
429 hold is waited for only when the hold ends within its minimum cool-down
(`content_sources.<source>.cooldown_min`, 60 s by default), at most two
minimum cool-downs per check and two re-asks per provider, and must then
answer afresh. A longer hold, a daily cap, an error or a spend refuses the
coin.

A check reports its first refusal. Coin selection for that attempt ends when
the refusal is from a rate limit, a timeout or an unavailable provider (a
transport failure or an HTTP 500-599), and also when
the first refusal is about this coin but the same check then met an
unavailable provider, a daily cap, or a 429 hold it did not wait for because
the hold ran past the bound, the re-ask limit or the check's deadline. A hold
skipped only because the check had already refused does not end selection.
Otherwise a refusal of one coin (a spend, another HTTP status such as 400 or
403, or an unusable reply) moves on to the next coin. Treating a 5xx as
provider-wide is a heuristic: a provider's 500 for one coin ends that
attempt's selection even if another coin would have passed.

The check at selection and the re-check before submit ask whether the coin is
unspent. The check before each broadcast, the first broadcast included, and
the delivery check ask with the signed transaction's txid: "spent by this
transaction" also passes. Bitails cannot name a spend, so it is set aside on
that question only when it gives its documented "cannot confirm" reply
(status `unknown` for that output, with no `spent` value: the field absent or `null`); any other unusable
reply refuses. At least one provider that can name a spend (WhatsOnChain or
BananaBlocks) must answer. Automatic adverts therefore need `whatsonchain` or
`bananablocks` in `[providers].order`: with only Bitails, a mint can be signed
but its broadcast and delivery checks always refuse, so the advert stays
pending.

At coin selection, at the re-check before submit and at the delivery check,
the check has no deadline of its own, and its spend answer takes at most
150 s. The check before each broadcast takes at most 30 s in all, mining-proof
fetch included (v3.10.2 gave the spend answer its own 30 s after the proof
fetch), because the posting pass holds its journal lock through it. It waits
only for a hold that ends within those 30 s. A longer hold refuses that
broadcast, and the node re-posts at the next block. Keep each provider's
pacing fast enough for one check's requests (raw transaction, block height,
mining proof, spend status) to fit well inside 30 s. A provider at very slow
pacing, for example the only provider at `burst` 1 and `rate_per_sec` 0.1,
can space those requests 10 s apart, so every broadcast check runs out of
time and a signed advert is never broadcast. The defaults (3 to 10 requests
per second) are well clear of this.

The waits are sized to the default `cooldown_min`. With `cooldown_min` at or
above 150 s, a 429 without `Retry-After` during a check with no deadline holds
that provider past the check's end, so the check refuses at once, as in
v3.10.2. A shorter `Retry-After`, or a hold already running that ends sooner,
is still waited out. One check has one wait budget, shared by its providers:
each wait must fit, with the waits before it, in two `cooldown_min` of the
provider being waited for. With different `cooldown_min` values, a check waits
at most two of the largest, and never past its time limit.

Selection checks one coin at a time, and each check's wait is bounded on its
own. A walk over several coins that each wait out a hold and are then refused
for their own reason therefore takes longer, up to one bounded check per coin.
The attempt runs in the background. Meanwhile it holds the node's advert
actions lock, also while a check waits out a hold, so the startup advert
sync, an operator advert withdrawal and the admin advert list can wait for it.
The next attempt starts fresh. A stop does not cut a check's wait short. If an
operator advert recovery is queued behind the attempt, the stop waits for the
attempt, at most until the service stop timeout (30 s in the unit
`anvil deploy` writes) ends the process. The next start resumes from the
posting record.

A funding refusal writes one Info line, `advert funding check refused`, with
its `class` (`rate_limited`, `timeout`, `not_enough_providers`, `spent`,
`unknown`, `source_not_found` or `proof_invalid`) and the `provider` that
refused, when one did. It is written once per attempt, in two cases:
- a mint's coin selection ends without a coin after a check refused one (the
  line names the last refusal);
- the re-check before submit refuses, for a mint or an automatic withdrawal.

No line is written in these cases:
- a coin is skipped or refused because a pending advertisement holds it;
- the re-check refuses while the node resumes a signed action that an
  interrupted attempt left behind;
- the check before a broadcast or a tracker delivery refuses.

Automatic mints and withdrawals and operator withdrawals use the same posting
record. A stuck action
appears in [Pending node advertisements](#pending-node-advertisements) with
the exact key for [offline recovery](#stuck-advert-recovery), which supports
any input count, multi-input withdrawals included.

## Pending node advertisements

The node records each SHIP/SLAP transaction in `nodepost.json`. One entry holds
the intent, signed transaction, chain outcome, local admission and per-tracker
delivery. A name is covered from reservation until its entry is removed.
Coverage pauses another mint for that name, including while a settled mint
still needs local admission.

The posting alarm appears as `wallet.nodepost` in `anvil doctor` and
`GET /admin/doctor`. Each pending row identifies the posting key
in the `topic` field, transaction ID, held funding outpoint and elapsed blocks.
`[wallet] node_post_alarm_blocks` defaults to 6. While an advert is pending,
the node keeps the topic's next mint paused and re-posts the saved transaction
on new blocks. Clients receiving HTTP 503 with “pending, repeat the same request”
should repeat the same request.

Tracker delivery has a separate warning. Local admission is retried as long
as it is needed. A tracker that still fails after seven days is dropped from
the entry. A settled transaction waiting on a tracker raises the delivery
warning.

A delivery counts only when the tracker admitted the advertisement. The node
reads the tracker's reply to the submission: for each topic it sent (`tm_ship`
or `tm_slap`), the reply must list the advert's output index as admitted. A
tracker that already holds the transaction, for example because it received it
from another tracker, answers 200 with an empty entry for the topic, so the node
then asks that same tracker once (`ls_ship` or `ls_slap`, by this node's domain,
identity key and topic) and counts the delivery only if the answer lists the
advert's outpoint. A 200 that leaves out a topic, is unreadable, or does not
admit or list the output does not count and is retried like a failed delivery.
A withdrawal creates no advert output, so a 200 counts for it. When a tracker
that never admitted the advertisement is dropped after seven days, doctor shows
`wallet.nodepost` reason `advert_tracker_not_admitted` with the tracker's host
in the `tracker` field. The warning is held in memory only: it clears when the
node restarts or when a delivery to that host next counts.

On upgrade from v3.10.1, the node imports `publication-delivery.json` into
the posting journal. The old file is removed after the journal is durable.
An interrupted upgrade can resume without duplicating a transaction.
Each imported entry recovers its names from its own SHIP/SLAP outputs and
covers only those names. An imported entry that withdraws adverts publishes only once a proof shows
its own txid mined, like every withdrawal; until then the node re-posts it on
new blocks. One that spends an output of an imported mint also waits for that
mint to finish publishing. It then keeps its own imported trackers and adds the
trackers that took each imported mint it spends, so a tracker that took a mint
before the upgrade still receives the withdrawal. A withdrawal the node makes
later of an imported mint's outputs, automatic or operator, also goes to the
trackers the node publishes to when that withdrawal is reserved, both while the
mint is still in the journal (sent only after the mint has finished) and after
it has left. v3.10.1 did
not keep the list of trackers that already took a mint, so this is the only
way such a withdrawal reaches a tracker that took the mint before the upgrade.
A tracker that never held the mint admits nothing for it. If a competing spend settles its inputs instead, it changes no
store and doctor reports `advert_withdrawal_lost`. An imported entry whose
names cannot be read is held, never published. While it is not admitted locally it pauses all automatic
advert mints and withdrawals, because its names are unknown. Doctor reports it
as `wallet.nodepost` reason `legacy_advert_names_unavailable`, naming the txid.
In practice this means a damaged file. To release it, stop the daemon and run
the following command as the daemon's account. It refuses while the daemon
holds the data directory lock, prints what the entry covers, then removes that
one entry. It never opens or changes the wallet.

```sh
anvil advert drop-import TXID -config /path/to/anvil.toml
```

A withdrawal, automatic or operator, is posted to the chain at once but is
admitted locally and sent to trackers only once it has settled as the node's
own transaction. Until then doctor shows it as posting work, never as the
delivery warning.

When a name is removed while its mint is still in the journal, the node
withdraws only that name's output, and the mint always finishes first. The mint
is admitted locally and delivered to every tracker on its list exactly as it
was signed, including the output being withdrawn, whether or not the
withdrawal could be signed yet. The withdrawal waits for the mint; when the
mint is done, the withdrawal goes only to the trackers that accepted the mint
(for an imported v3.10.1 mint, also to the trackers configured when the
withdrawal was reserved, see above), with a fresh seven-day delivery window.
Except for an imported v3.10.1 mint, a tracker that dropped the mint after
seven days, or one configured after the mint, never receives the withdrawal.
An operator revoke of such an output follows the same order; while the mint
has not settled, it gets “pending, repeat the same request” with nothing
reserved. An operator selection that spans more than one journaled mint, or a
journaled mint and an already finished one, gets the same answer until every
journaled mint has finished (at most the seven-day tracker limit). To proceed
at once, split the selection into one request per mint. The remaining outputs stay live from the original mint, without a
second mint.

When a mint leaves the journal, the journal keeps a small record of the
trackers that accepted it and its live advert outputs. A later withdrawal of
one of those outputs goes only to those trackers. A withdrawal with several
inputs goes to the union, over its inputs, of the trackers that took each
input's mint, and an input with no record adds the current tracker set: every
holder of any input sees the spend, and a tracker that never held an input
admits nothing for it. The record shrinks as the
node's withdrawals settle and is dropped when no output is left. The journal
keeps at most 128 such records and drops the oldest past that. An advert with
no record (published before v3.10.2, or past the limit) is withdrawn through
the current tracker set. A record of an imported v3.10.1 mint lists only the
trackers that took it after the upgrade, so a withdrawal of its outputs also
goes to the current tracker set.

The removed name stays advertised from the moment its mint is published until
the withdrawal has settled and reached each store that took the mint. If one
of those trackers keeps failing, that can last up to the seven-day tracker
limit.

If a withdrawal loses to a competing spend, it changed no store: the advert
stays listed locally and at the trackers. The wallet keeps the advert output
unspendable after the loss (it never restores the inputs of a failed action),
so the node does not try that output again. The entry stays in the journal,
keeps covering its names, and doctor reports `wallet.nodepost` reason
`advert_withdrawal_lost` naming the output. Releasing that output needs
offline recovery support for a lost withdrawal, which this release does not
have; the stuck advert recovery below does not apply to it.

A withdrawal that names a parent mint the journal no longer holds comes from
an incomplete restore of `nodepost.json`. It is held: never signed, admitted or
sent. Doctor reports reason `advert_parent_missing`. Stop the daemon and
restore a complete copy of the journal.

### Stuck advert recovery

The simplest recovery is to **wait**. A locally verified mining proof settles
the advert. A competing spend settles the failure only once its proof is
verified against local headers, it spends one of the original inputs, and it reaches
six confirmations.

For a stuck advert transaction, stop the daemon for that config and run the
following command as the daemon's account. The command
refuses while the daemon holds the data directory lock.

```sh
anvil wallet replace-advert TOPIC -config /path/to/anvil.toml
```

The replacement spends the complete input set, meaning every original outpoint
and no additional outpoints. Before it builds a replacement, the command asks
only the enabled sources, at their configured URLs, and sends them txids and
outpoints only:

- each input's spent status: every provider in `[providers].order`, at its
  `[providers]` URL;
- the raw bytes of the original, of a reported spender and of its parent: the
  local tx folder (`content.tx_folder`), then those providers;
- the status of a reported spender and of a parent the spend check needs: ARC
  when `[arc]` is enabled, then the `whatsonchain` provider at
  `providers.whatsonchain_url`, only when `whatsonchain` is in the order;
- merkle proofs: ARC, then those providers.

No lookup falls back to a public host.

**The original's status check.** Before any spend check, the command asks
every configured status source about the original's txid from the journal. It
needs no raw bytes. The status sources are:

- each resolved broadcaster of kind `arc` or `bsv-broadcaster`, one request
  each. These are the `[[arc.broadcasters]]` entries, or, when `[arc]` is
  enabled with no list, the default broadcasters it resolves to (the `[arc]`
  URL as an `arc` entry, the default `bsv-broadcaster`, and the
  submission-only kinds). Kinds `whatsonchain`, `bitails` and `bananablocks`
  only accept submissions and are never asked;
- the `whatsonchain` provider at `providers.whatsonchain_url`, only when
  `whatsonchain` is in `[providers].order`.

Every answer is read the same way, whatever its source, with a leading
byte-order mark dropped. In a JSON object, keys match in any letter case, as
the node's JSON parser matches them (so `txStatuſ` is `txStatus`). An
answer is for this txid when its `txid` names it in any letter case, with
surrounding whitespace ignored. Fields of an unexpected type never hide the
rest of the answer.

Mined signs are read from the top-level fields of the answer, and from the
elements of an answer that is a top-level JSON array; never from nested
objects, because a tx-info record's nested `vin[].txid` names its parents and
would be misread as being about them. A status is the one exception: a status
that is not a JSON string (an array or an object) has every string inside it
read, at any depth. A mined sign counts even when the answer has no `txid`;
only an answer whose `txid` names a different transaction is set aside, even
when another `txid` key in it names this one; a txid in reversed byte order
counts as a different transaction. A body that is not one JSON value
(concatenated values, trailing bytes, plain text) is never clean, and counts
as mined when a value read before the break shows a mined sign or its text,
with whitespace and format characters removed, contains a mined status word
in any letter case; heights, block hashes and confirmations in such a body
are not read.

The check has three outcomes:

- **mined reported:** any answer not about another txid indicates mined in
  any form,
  whatever the other fields hold:
  - its status (`txStatus`, else `status`), with all whitespace and invisible
    format characters (such as a zero-width space) removed and in any letter
    case, is `MINED`, `IMMUTABLE`, `CONFIRMED`, `MINED_IN_STALE_BLOCK` or
    `STUMP_PROCESSING`, or contains `MINED`; for a status that is not a
    string, any string inside it does;
  - a height (`blockHeight` or `height`) is present and is not null, 0 or
    `""`, in any type: a string, a negative number or a fraction counts;
  - a block hash (`blockHash`) or a merkle path (`merklePath` or
    `merkle_path`) is present and is not null or `""`;
  - `confirmations` is present and is not null or 0, in any type.

  One mined answer anywhere refuses. That includes every answer seen during
  the run, not only the status check's own requests: the proof lookups for
  the original and every retry. A later answer that says not mined, an error
  or a timeout does not undo it. The command refuses with
  `nodepost_replacement_refused_original_reported_mined` and builds nothing.
  The report never settles the advert; settlement still needs a verified
  proof. Wait, with the daemon running normally, for the proof to arrive, or
  check the original's status at that source.
- **clean:** at least one source gave a clean answer for this txid, and no
  answer indicated mined. A broadcaster's answer is clean only when it is an
  HTTP 200, one JSON object whose every `txid` names this txid, with none
  of the mined signs above and one string status from the known non-mined
  list: `QUEUED`, `RECEIVED`, `STORED`,
  `ANNOUNCED_TO_NETWORK`, `REQUESTED_BY_NETWORK`, `SENT_TO_NETWORK`,
  `ACCEPTED_BY_NETWORK`, `SEEN_IN_ORPHAN_MEMPOOL`, `DOUBLE_SPEND_ATTEMPTED`,
  `SEEN_ON_NETWORK` or `REJECTED`. A `bsv-broadcaster` status is first read
  as its status query reads it: `SEEN_MULTIPLE_NODES` is `SEEN_ON_NETWORK`,
  and a `REJECTED` needs its verdict detail. The `whatsonchain` provider's
  answer is clean when it is its record of this txid with none of the mined
  signs, or its not-found. Only then does the command go on to the spend
  checks.
- **unavailable:** no status source is configured, or none answered cleanly:
  an error, a timeout, a 5xx, a broadcaster's 404, a body that is not one
  JSON object, a reply naming another txid, or a broadcaster status that is
  `UNKNOWN`, blank, null, missing or not in the list above. An unknown or
  blank status is no answer, never clean. The command refuses with
  `nodepost_replacement_refused_no_status_source` and builds nothing. With no
  source configured, enable `[arc]` with an `arc` or `bsv-broadcaster` entry,
  or add `whatsonchain` to the order (its URL may point to a compatible
  mirror), then rerun.

A broadcaster's 404 is not evidence: a broadcaster answers 404 for any
transaction it was never given, so it counts as no answer, neither clean nor
mined. A node without `whatsonchain` in `[providers].order` therefore cannot
recover an original that never reached a broadcaster: the check ends
unavailable. Add `whatsonchain` to the order (it is in the default order) and
rerun. The default config is unaffected.

Each refusal by the status check also writes one line to standard error,
`original status check:` followed by its code
(`nodepost_replacement_refused_original_reported_mined` or
`nodepost_replacement_refused_no_status_source`). A clean check writes none.

Offline recovery fails closed: it refuses while no configured status source
answers cleanly, so a source outage blocks recovery until it clears, and a
source that wrongly reports the original mined blocks it until that source
corrects its answer. Each check belongs to one attempt. Nothing is remembered
between attempts: the next run asks again, and its own answers decide.

The command saves the replacement beside the original and prints
its txid after the save. Restart the daemon normally. It tries both saved candidates and
waits for six confirmations before merging the winner's proof and retiring the
loser. A `journal_blocked` or `wallet_readback_failed` result requires
investigation before further recovery. An interrupted replacement leaves a
`recovery_interrupted` alarm and the daemon wallet disabled. With the daemon
stopped, rerun the same `anvil wallet replace-advert` command for that topic.
It resumes from the saved stage. If the wallet restores the original claim,
the command reports `nodepost_coin_freed_no_replacement_saved_original_claim_restored`
and the daemon can continue posting the original.

A rerun without a committed replacement checks eligibility again when its
marker is `prepared`, or when the wallet reads back that the original still
holds every input. If an input is no longer unspent at every provider, or the
original has mined or is reported mined, and the original still holds every
input, it answers the refusal code (`nodepost_replacement_refused` or one of
the codes above) and clears the alarm. When that read-back fails, the rerun
skips the check and may only complete a replacement the wallet already
committed; it never builds a new one.

A first run that fails after the release step and before the signed
checkpoint reports `nodepost_coin_freed_no_replacement_saved`, even when the
wallet rolled the release back; rerun the command to settle the alarm. A run
that the wallet rolls back after the signed checkpoint reports
`nodepost_offline_recovery_required`; rerun it the same way.

`nodepost_coin_freed_legacy_release` names a `coin_freed` marker written by a
development build before the release step became transactional: the
original's single input was released and no replacement was saved. A rerun
cannot finish that state, and the daemon wallet stays closed while the marker
exists. With the daemon stopped, as the daemon's account, replace the marker
with one that holds only the topic, keeping its private mode, then rerun the
same command:

```sh
umask 077; printf '%s' TOPIC > /path/to/data_dir/nodepost-recovery
anvil wallet replace-advert TOPIC -config /path/to/anvil.toml
```

That run treats the marker as `prepared`: it checks eligibility again (the
original's status and every input at every provider) and builds a replacement
only if every check passes; otherwise it refuses and signs nothing. Because
the input is already released, a refusal there cannot clear the marker: the
command reports `nodepost_offline_recovery_required`, the marker stays and the
daemon wallet stays closed. To tell the cause, read standard error: an
`original status check: nodepost_replacement_refused_no_status_source` line
means no status source answered cleanly (an outage), and an
`original status check: nodepost_replacement_refused_original_reported_mined`
line means a source reported the original mined. With neither line, the
status check passed or did not run, and the refusal came from a proof of the
original or from the spend checks; check the original's status at your source.
When the refusal came from an outage or a spend answer that has since
cleared, rerun the same command. When the original has mined, this release
has no supported step for that state: keep the daemon
stopped, keep the marker, and preserve the journal and database unchanged.
Removing the marker would let the daemon spend a coin the chain has already
spent.
Preserve the journal and database together.

When retiring a topic, run the app's own readiness check first. Then use
`anvil topic remove` or an explicit withdrawal, wait for the withdrawal
transaction to mine, and decommission the node last.

### Wallet toolbox release gate

Whenever the pinned Go Wallet Toolbox version changes, run the local BSV
regtest arms for proof merge, competing-spend settlement and both replacement
outcomes, together with the toolbox lifecycle and recovery tests.

```sh
CODEX_NET=1 ANVIL_NOSEND_REGTEST_BIN=/path/to/bitcoin-sv/bin \
  go test -race -count=1 -timeout 30m \
  -run '^(TestNoSendLifecycleRegtest|TestNoSendStuckRegtest|TestNodePost(Regtest|RecoveryRegtest))$' \
  ./internal/wallet
```

Proof-bearing internalization into a same-wallet `noSend` action is pinned
toolbox behavior checked by this gate. BRC-100 leaves the same-wallet merge
behavior unspecified. [BRC-100 wallet interface](https://github.com/bitcoin-sv/BRCs/blob/87bdb5898a2718025c8b52f60af7d825c65b02ae/wallet/0100.md#the-wallet-interface).

## Test an operator notification target

`POST /admin/alerts/test` sends one test to each notification target the running
node has set, so you can tell the receiver works before anything breaks. It is
operator-only (token or an `api.operator_keys` identity), not grantable to a
side-car, and answers the browser preflight like every `/admin` route.

| Target | Setting | What is sent |
|---|---|---|
| `webhook` | `ops.alert_webhook_url` | One POST through the alert webhook's own client, timeout (10 s), no redirects and proxy rules, with the fixed alert body: row `ops.alert_webhook`, status `ok`, summary `test alert` (and `label` when `ops.alert_label` is set). It does not count against the per-row alert limit and never delays a real alert still owed. The `ops.alert_webhook` doctor row's `last_error` reflects it: a failed test sets it, a success clears it unless a real alert is still owed. A failed test's `last_error` stays on that row until the next test or the next real alert POST, so on a healthy node it can stay for a long time. The webhook does not follow redirects (a 3xx is `status`). |
| `ping` | `monitor.ping_url` | One GET through the heartbeat's own client (30 s timeout). It follows redirects as a real heartbeat does, so a 3xx that ends in a 2xx counts as sent. |
| `fail` | `monitor.fail_url` | Only when named. One GET to the fail URL, then, if the node is healthy by the heartbeat's own health check, one ping, so an external check turns green again. The answer reports the fail request. The fail and trailing ping requests use the heartbeat's client too: 30 s each, redirects followed. |

With no body (or an empty `targets`) the test covers every target that is set,
except `fail`. `targets` lists names; duplicates collapse; an unknown name is
`400 ERR_ALERT_TEST_INVALID`. The answer is
`{"results":[{"target":"webhook","sent":true},{"target":"ping","sent":false,"error":"timeout"}]}`
in the order webhook, ping, fail. `error` is one of the fixed codes of the
`ops.alert_webhook` row's `last_error`: `status` (not a 2xx answer, a redirect
included), `timeout`, `dns`, `connect`, `tls`, `proxy_unreachable`,
`onion_needs_proxy`, `refused`, `other` (or `canceled` if you hang up). It is
never raw error text and never a URL.

Refusals come before anything is sent:

- `409 ERR_ALERT_TEST_NOT_CONFIGURED`: a named target is not set (or, with no
  body, none is set).
- `409 ERR_ALERT_TEST_RESTART_PENDING`: a tested target's key
  (`ops.alert_webhook_url`, `monitor.ping_url`, `monitor.fail_url`) is in
  `restart_needed_keys` of `GET /admin/node`, because testing the running URL
  would mislead. With no body this also covers a target saved but not yet
  running. Restart, then test.
- `409 ERR_ALERT_TEST_RESTART_PENDING` also when the webhook is among the
  targets (named, or by default) and `ops.alert_label` is in
  `restart_needed_keys`: the webhook body carries the running label, so a test
  now would send an old or missing one. Restart, then test; a `ping` or `fail`
  only test is not affected.
- `429 ERR_ALERT_TEST_RATE` with `Retry-After` in seconds: one test per minute
  per node, shared by every target. A refused request does not use it up.

Timing: the sends run one after another, so a full test of every target can
take about 100 s (webhook 10 s, ping 30 s, fail 30 s, then the trailing ping
30 s) when receivers hang. A client or reverse proxy in front of the node
should allow that, or test one target at a time (`{"targets":["webhook"]}`).
The node keeps sending and spends the one-per-minute limit if the caller hangs
up first. `anvil alerts test` waits up to 150 s.

The CLI is `anvil alerts test [-target webhook|ping|fail] [-json]`; `-target`
repeats or takes a comma list. It prints one line per target (`webhook: sent`,
`ping: failed (timeout)`) and exits 1 if any target failed or the node refused;
a rate refusal names the wait (`retry after 40 s`, from `Retry-After`).
No line, log record or doctor field carries a URL.

The webhook body gains one optional field, `label`: the private name from
`ops.alert_label`, present only while that setting is set. It is only in the
webhook body, for real alerts and the test, and `node` is unchanged. See
[Settings](settings.md).
