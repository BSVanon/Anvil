# Anvil v3.9.2 release notes

This is the last release before the v4 freeze. It tightens topic rules, the
owner relay, SHIP/SLAP discovery, GASP sync and the storage host. It adds no new
primitive family. The [contract](../V4_CONTRACT.md) still names the families.

## Read before you upgrade

- A node on v3.9.0 may upgrade straight to v3.9.2. Read the v3.9.1 notes too:
  everything in v3.9.1 is included here.
- Upgrade with `sudo anvil upgrade`, one run per box, as always.
- **Topic rules have an owner now.** On a node, the first public envelope on a
  topic that carries a payment or token rule pins its signer as that topic's
  rule-setter. Only that signer can change the rule later. Other signers,
  backdated envelopes and `private` envelopes cannot. An operator can set or
  clear a pin with `anvil topic-rule list`, `set TOPIC SIGNER` and `clear TOPIC`,
  with `GET`, `PUT` and `DELETE /admin/topic-rules`, or with
  `api.app_payments.topic_rule_signers` in the config. See [Payments](../PAYMENTS.md).
- **First boot leaves ephemeral-only topics unclaimed.** Ephemeral envelopes
  do not survive a restart, so a topic whose rule came only from ephemeral
  envelopes has no pin after the first v3.9.2 boot. The first public
  rule-bearing envelope the node then receives claims it, whoever signed it.
  To hold such a topic, run `anvil topic-rule set TOPIC SIGNER` right after the
  upgrade.
- **Far-future envelopes are refused.** An envelope dated more than
  `envelopes.max_future_skew_secs` (default `600`) past the node's clock is
  refused: `POST /data` answers `422`, and gossip and catch-up drop it. A
  timestamp of `0` is still accepted. Stored envelopes are not deleted.
- **`ls_ship` and `ls_slap` answer in a new shape.** They answer
  `POST /lookup` and `POST /overlay/query` as a canon `output-list`, with the
  advertisement's BEEF and an `outputIndex`. They used to answer `freeform`
  bare outpoints. The node gives one advertisement per identity key, domain and
  topic (or service): the newest stored. Clients that parsed the old outpoints
  must change. `limit`, `skip` and the cursor headers work as for any lookup.
- **The owner relay is operator-only by default.** The new `relay.allow` key is
  `operator` (default), `listed` or `open`. Before, any identity the node
  admitted could use `POST /relay/q`. A caller who is not allowed gets
  `403 ERR_RELAY_NOT_ALLOWED` before anything is spent. Set `relay.allow =
  "open"` to keep the old behaviour.
- **Advert upkeep now revokes surplus duplicates.** Each cycle the node revokes
  its own stale adverts and any older duplicate of an advert it still hosts.
  Each revoke pays a small network fee from the node wallet. A node that has
  built up duplicates pays these once, while it cleans up, so keep the node
  wallet funded. The default path builds up to two
  revoke transactions per cycle. A tripped advert mint limit also pauses
  revokes for that cycle.
- **Store faults answer a retryable 503.** `POST /data` and `POST /node/publish`
  answer `503 ERR_STORE_UNAVAILABLE` with `Retry-After: 1` when the node's
  envelope store fails. Nothing was stored, so send it again. If a topic's pin
  cannot be read or written, the answer is `503 ERR_TOPIC_RULE_UNAVAILABLE`.
  Reads of a topic whose stored pin cannot be decoded answer that same 503,
  never the node's own price or a free answer, until an operator sets or
  clears the pin with `anvil topic-rule`. Validation refusals stay `422`.
- **BRC-31 failures answer a fixed 401.** A message that fails for a reason the
  node does not name answers `401 ERR_AUTH_FAILED`, with no
  `x-bsv-auth-version` header and no underlying error text. A certificate
  watch outage on the handshake answers a coded 503.
- The TypeScript client now depends on `@bsv/sdk` 4.x. Clients that send
  raw-byte bodies over BRC-31 need 4.x or later.

## New

### Messaging and data

- `anvil topic-rule` and `/admin/topic-rules` list, set and clear topic
  rule-setters. `GET /topics/{topic}` shows a pinned signer to anonymous callers
  only after that signer has a stored public envelope on the topic.
- Ephemeral pins lapse when their envelope does. Later envelopes from the
  pinned signer extend the pin. A durable envelope from it makes the pin
  permanent. At most 10,000 expiring pins are stored, and an operator health
  check warns at the cap.
- `relay.allowed_identities` lists the extra identities for `relay.allow = "listed"`.

### Overlay

- GASP sync backs off a failing peer and topic pair. The skip starts at one
  sync interval and doubles to `overlay.gasp_sync_backoff_max_secs`. A pull that
  returns a full page without moving its cursor counts as a failure. A run
  where every due pull failed is not recorded as a fresh sync.

## Config keys added

All keys are in [Settings](settings.md).

| Key | Default | Meaning |
|---|---|---|
| `relay.allow` | `operator` | Who may use the owner relay: `operator`, `listed` or `open`. |
| `relay.allowed_identities` | `[]` | 33-byte public keys in hex, used only when `relay.allow = "listed"`. |
| `envelopes.max_future_skew_secs` | `600` | How far past the node's clock an envelope's timestamp may sit. Range 60 to 86400. |
| `api.app_payments.topic_rule_signers` | `[]` | Entries `<topic>=<signer pubkey hex>`. Applied at boot as permanent operator pins. |
| `capbox.toll_max_bindings_per_owner` | `2000` | Toll quote bindings one queue owner may hold, out of `capbox.toll_max_bindings`. |
| `overlay.gasp_sync_backoff_max_secs` | `86400` | Cap on the GASP skip for one failing peer and topic pair. Range 60 to 604800. |

## Changed

- Toll quotes are capped per owner as well as node-wide. A quote past the cap
  answers the same `429 ERR_RATE_LIMITED`, for that owner's queues only.
- A paid `/renew` holds the object from before the charge to the end of the
  request. A concurrent renewal, takedown or expiry sweep can no longer refuse
  a paid renewal. `/renew` answers `503 ERR_STORAGE_BUSY` (`Retry-After: 1`)
  or `503 ERR_RENEWAL_PENDING` (`Retry-After: 60`) before any charge. A renewal
  retry after a lost result matches the term it started from.
- Storage host: `GET /list` carries a `truncated` flag. `anvil deploy` checks the
  storage caps of all nodes it sets up on one disk together. A refused storage
  setting names the storage reason. `/cdn` downloads use a stepped write deadline. A download ends
  after 6 hours, or when its average rate falls under 16 KiB/s after the first
  minute. Identity import checks the bundled storage cap.
- A peer envelope that meets a local store fault is not delivered, forwarded or
  marked seen, and the sending peer's rate allowance is given back. Catch-up
  stops at that page and asks again.
- Dependencies: go-wallet-toolbox v0.192.3. go-sdk stays at v1.7.10; v1.7.11 was
  evaluated and not adopted in this release. go-overlay-services stays at v1.3.1.
  The toolbox's new requeue handling is not used by Anvil's runtime: Anvil does
  not start the status synchronizer that would trigger it.
- The mesh heartbeat topic never pins a rule-setter. Its paid reads still
  follow the newest visible envelope.
- Public docs and code comments no longer name an app, network or hosting service.

## Fixed

- SHIP and SLAP advert upkeep now reads library record txids in their stored
  byte order, skips an advert with no stored BEEF, and reconciles on every
  cycle, including while a delivery is pending.
- GASP sync asks for inputs it does not hold by their root graph, finishes a
  page past refused items, and holds the cursor on this node's own state faults.
  Member sync no longer holds a pair forever when a dependency's parent is not mined.
- Fatal exit lines are never suppressed by the log limiter. A failed feed purge
  no longer stops the retention sweep. Default-error captures name their location.

## Known limits

- **Topic pins are per node.** Two nodes can pin different signers for one
  topic, because each uses its own receive order. After a restart, catch-up runs
  newest-first. The operator override fixes both. A publisher that always signs
  timestamp `0` stays fixed at its first rule.
- **Pin expiry follows the wall clock** and runs while the node is down. A
  forward clock step lapses pins early. Every stored pin counts toward
  `max_durable_store_mb`. At the 10,000 expiring-pin cap, a new ephemeral-only
  claim forms no pin, and a later durable rule envelope from anyone can claim
  the topic. To hold a topic, post one durable rule envelope or set the signer.
- **Advert upkeep.** "Newest" means newest stored on this node. A genuine older
  advert stored again later (a store reset or migrated data) is kept, and the
  newer one is revoked. Never run two boxes with one identity key: each revokes
  the other's adverts. An advert with no stored BEEF is skipped and logged each
  cycle, and never cleaned up. A stop between a revoke being signed and its
  delivery record can leave a stale overlay record. The wallet then refuses the
  spent input each cycle. No funds are lost.
- **`ls_ship` and `ls_slap` paging.** `limit` and `skip` select stored records
  before duplicates and unstored adverts are dropped. A page can be short or empty.
- **GASP sync.** Older peers answer the member route with errors, so an upgraded
  node backs off those pairs (one hour first, doubling to the cap) until the
  peer upgrades. A very slow peer can delay the pairs after it in one run. An
  item that always times out holds its pair. A local corruption holds every pair
  that touches it. A peer still on v3.9.1 that sits behind 100,000 or more
  consecutive dead index entries stops pulling that topic without saying so;
  upgrading it fixes this.
- **Storage host.** A takedown during a paid renewal takes effect right after
  that renewal is served. A combined cap check sees only the nodes in one
  deploy run. A later single-node deploy, `config set` or settings write is
  checked per node. A local wallet or disk call that never returns can delay
  one object's sweep or takedown.
- **No refunds for paid node services.** A payment buys one attempt. A wallet,
  disk or submit failure, a dropped connection or a stop after payment is not
  refunded or retried for the payer.
- **Owner relay.** An identity the relay admits can tell, by timing, a refused
  connection from a timed-out one, so it can probe which ports of a public host
  answer. In proxy mode the proxy's own rules apply. Both are confined to the
  operator at the default `relay.allow`. Weigh them before choosing `listed`
  or `open`.
