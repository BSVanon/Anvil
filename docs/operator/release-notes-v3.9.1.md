# Anvil v3.9.1 release notes

This release closes the gaps in the nine primitive families. It is the set
that freezes as v4. See the [contract](../V4_CONTRACT.md) for the families, the
payment label and the named divergences.

## Read before you upgrade

- The capability queue, feed, claim pool, web push, owner relay and OHTTP
  features are on by default (`capbox.enabled`, `feeds.enabled`,
  `push.enabled`, `relay.enabled`, `ohttp.enabled`). Each is a public route set
  with its own limits. Set the key to `false` to turn one off.
- Payment channels (`channels.enabled`) and the storage host
  (`storage.enabled`) are off by default.
- Public `GET /stats` now shows traffic counters for completed hours only, with
  no earnings. Live SPV counts and sources moved to the operator view
  (`GET /admin/node`). Set `stats.public_traffic = false` to hide the counters.
  Monitoring that read those fields from public `/stats` must read
  `/admin/node` instead.
- Log lines no longer carry a client address. `log.client_addresses` defaults to
  `off`. Set `prefix` or `full` if you want addresses back outside the
  messaging family, which never logs one. See the
  [logging policy](../LOGGING_POLICY.md).
- Every address the node parses is now checked for its base58 checksum. A
  configured address with a bad checksum is refused.
- The fixed-address payee is deprecated. `payment.legacy_fixed_payee` stays
  `true`, so older clients keep working. Move clients to the script in the
  offer, then set it to `false`.
- An invalid BRC-105 payment is answered 400, not the 402 that the BRC text
  says. This follows the TypeScript reference middleware. A stock client that
  gets a 400 does not pay again.
- The node's wallet database opens with write locks taken at the start of a
  transaction and with explicit connection limits. Concurrent wallet actions
  now queue instead of failing with "database is locked".
- The node refuses a wallet `createAction` that uses the node's reserved action
  label (400).
- At start the node aborts unsigned wallet actions left by a stop in the
  middle, and warns with the count left if it reaches its page limit.
- The first start after the upgrade migrates the node wallet's database: the
  wallet library adds an index through its automatic migration. The start may take
  longer on a wallet with many stored outputs.
- Upgrade with `sudo anvil upgrade`, one run per box, as always.

## New

### Messaging

- Capability queues. An owner's receive queue takes sends at `POST /q/{id}`
  with no sender identity and stores none. Owners manage them over BRC-31 at
  `/queues/*`. Secrets rotate with a promised grace period.
- Paid queues. A queue can carry a toll. A quote draws a BRC-29 key ID from
  one of the owner's claim pools, and the delivered message carries a
  node-set `toll` receipt the owner can internalize.
- Feeds. An owner posts opaque ciphertext. Members read with a per-member
  secret at `GET /f/{id}` and no login. Posts never leave the node.
- Claim pools. Anyone claims one opaque item with `POST /pool/{id}/claim`. A
  single-use item needs the capability of a live queue of the same owner.
- Web push. An owner registers a browser push subscription over BRC-31
  (`/registerDevice`, `/devices`, `/unregisterDevice`).
- Owner relay. An admitted identity sends a signed envelope to a public queue
  on another host with `POST /relay/q`. There is a free hourly allowance per
  client address, per identity and for the node, a per-host limit, and a paid
  fallback.
- Backup homes work on any mesh, open or closed. A home tracks what each
  co-home still owes and retries with backoff. An acknowledgement at one home
  clears the copy at the others. A paid-queue copy carries its toll receipt to
  the named homes only.
- The oblivious HTTP gateway (RFC 9458) at `/.well-known/ohttp-gateway`. See
  [OHTTP](ohttp.md).
- The canonical `recipients[]` send and `GET /permissions/quote`.

### Payment

- BRC-105 payment on every paid route, with Atomic BEEF and durable recovery
  records. The operator lists and deletes the records with
  `GET`/`DELETE /admin/brc105/recovery` and the matching CLI.
- Payment channels (`bsv-channel/v1`), off by default. Operator routes
  `/admin/channels` list, close and return them.
- Earnings are kept in separate wallet pots, and `anvil wallet withdraw` moves
  them out. `anvil wallet` shows the funding address, balance and bond, scans,
  lists outputs and sends.
- `wallet.bond_sats` and `bond.min_sats` (both `0`) keep proof of funds and
  publish an advisory bond.

### Content and storage

- The storage host: `/quote`, `/upload`, `PUT /put`, `/find`, `/list`,
  `/renew` and `/cdn/{objectID}`, with takedown, a hash blocklist and pull by
  hash. See [Storage host](storage.md).

### Overlay and chain

- `overlay.publish_topics` publishes SHIP and SLAP adverts for exactly the
  hosted names you list, on any node.
- A declared topic stops admitting new outputs at its byte quota, charged one
  BEEF per transaction.
- A transaction that spends a topic's outputs and admits nothing is passed on
  to the topic's other hosts, as the reference engine does.
- Outbound overlay work has per-host and daily limits (`good_neighbour.*`).
  Doctor reports a duplicate advert, a tripped limit or a refusal alarm.
- The chaintracks v1 header source answers `getChain`, `getInfo`,
  `findChainTipHeaderHex`, `findChainTipHashHex` and `getHeaders`.
- `GET /data` filters by signer with `pubkey`, up to 100 keys.

### Operations

- Persistent traffic counters by family. See [Counters](counters.md).
- `log.client_addresses`, with one helper for every client address that
  reaches a log. See the [logging policy](../LOGGING_POLICY.md).
- One outbound network layer with an optional SOCKS5 proxy (`net.proxy`,
  `net.proxy_mode`). See [Proxy and Tor](proxy-and-tor.md).
- A service registry: `anvil info` and `/admin/node` show what is on and off,
  and `anvil config show --changed` lists overrides.
- A heartbeat monitor (`monitor.ping_url`, `monitor.fail_url`).
- `anvil` commands for storage, wallet, boxes, channels, OHTTP and BRC-105
  recovery records, each with an admin route. See [Admin API](admin-api.md).

## Config keys added

All keys are in [Settings](settings.md). The defaults:

| Section | Keys and defaults |
|---|---|
| `[capbox]` | `enabled=true`, `rotation_grace_seconds=600`, `max_boxes_per_owner=32`, `box_rate_per_minute=60`, `pools_per_owner=16`, `pool_max_items=1000`, `toll_quote_ttl_seconds=300`, `toll_max_bindings=100000`, and the other `capbox.*` limits |
| `[feeds]` | `enabled=true`, `max_feeds_per_owner=16`, `max_members_per_feed=256`, `max_post_bytes=65536`, `max_posts_per_feed=1000` |
| `[push]` | `enabled=true`, `coalesce_seconds=30`, `max_devices_per_owner=10`, `max_subscriptions=10000` |
| `[relay]` | `enabled=true`, `price_sats=10`, `max_body_bytes=1048576`, `free_per_address_per_hour=120`, `free_per_identity_per_hour=120`, `free_node_per_hour=3600`, `per_host_per_minute=300` |
| `[ohttp]` | `enabled=true`, `per_minute=600`, `max_in_flight=64`, `shared_limit_factor=10`, `key_grace_minutes=1440` |
| `[channels]` | `enabled=false`, `default_lock_blocks=1008`, `min_fee_sats=100`, and the other `channels.*` limits |
| `[storage]` | `enabled=false`, `max_bytes=0`, `min_free_bytes=5368709120`, `max_object_bytes=1073741824`, `price_per_gb_month_sats=100000` |
| `[messaging]` | `backup_homes=true`, `backup_home_peers=32`, `private_home_max_members=10000`, `private_home_max_ttl=2592000` |
| `[net]` | `proxy=""`, `proxy_mode="off"` |
| `[log]` | `client_addresses="off"`, `repeat_limit_per_minute=20` |
| `[stats]` | `public_traffic=true` |
| `[good_neighbour]` | `advert_mints_per_day=200`, `sends_per_host_per_minute=300`, `refusal_alert_percent=50` |
| `[monitor]` | `ping_url=""`, `fail_url=""`, `ping_interval=10m`, `disk_floor_bytes=1073741824` |
| `[payment]`, `[wallet]`, `[bond]` | `payment.legacy_fixed_payee=true`, `wallet.bond_sats=0`, `bond.min_sats=0` |
| `[overlay]` | `publish_topics=[]` |

## Changed

- Cross-node messages are origin-attested gossip. The listing shows
  `senderAttestedBy`. See the [contract](../V4_CONTRACT.md).
- Session caps for BRC-31 apply per source and per identity, and the body read
  from a peer's handshake answer is capped at 64 KiB for a refusal and 1 MiB
  otherwise.
- Dependencies: go-sdk v1.7.10, go-wallet-toolbox v0.192.2, go-bsv-middleware
  v0.16.7. An auth client now re-handshakes once when the server drops its
  session.
- Public docs: [Building on Anvil](../BUILDING_ON_ANVIL.md) covers each new
  primitive, and the [API reference](../API_REFERENCE.md) lists every new
  route.

## Fixed

- The toll binding count stays exact when a sweep and a purge delete the same
  binding. A failing sweep is logged and the request proceeds. If the node
  cannot count the binding index at start it still opens, and refuses new
  quotes until a sweep pass counts it.
- Toll key IDs must be canonical base64. Line-break spellings are refused.
- Channel record versions are store-wide, so a copy read before a delete and
  re-insert is never reused. A close rebroadcast uses the same height estimate
  as the due check.
- A BRC-121 payment served on the recovery retry is counted once.
- A failed compaction of the BRC-105 journal is logged and retried. It no
  longer stops paid requests.
- Block and unblock are refused while the blocklist failed to load. A write
  failure answers a fixed 500.
- The outer OHTTP body is released once decrypted, so a large inner body is
  not starved.
- Backup-home retries stop for a disconnected co-home, and an oversized
  catch-up item is never owed.
- Legacy overlay migration and the envelope index pass skip and count
  unreadable records.
