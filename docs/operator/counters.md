# Traffic counters

The node counts what it carries, by family, and keeps the counts across
restarts. A count is a number. It never names a topic, an identity, a peer, a
client address or a payer.

## What is kept

- The counts live in `<data_dir>/counters`.
- The node keeps 48 completed hourly buckets, so about two days of history, and
  adds each count to a running total.
- It writes to disk about once a minute and at shutdown. A crash can lose the
  last minute.
- The counters are not a Prometheus endpoint. Read them from `GET /stats` or
  `GET /admin/node`.

## Public view

`GET /stats` carries a `traffic` block only when both are true:

- `stats.public_traffic` is `true` (the default);
- the node is open and listed.

A closed or unlisted node never shows it. The block holds family totals and
`last_24h`, both counted to the end of the last completed hour, and `as_of`,
the start of the current hour. The current hour is not shown, so a reader
cannot watch single events. Earnings are never public. See the
[API reference](../API_REFERENCE.md#traffic-counters-on-stats-v391).

Public families:

| Family | Counts |
|---|---|
| `broadcasts_accepted` | Transactions accepted for broadcast |
| `overlay_submits_admitted` | Overlay submissions that admitted an output |
| `lookups_answered` | Overlay lookups answered |
| `envelopes_relayed` | Gossip envelopes relayed, not counting private ones |
| `messages_delivered` | Messages delivered to a box, not counting those that came through a closed mesh or a private peer class |
| `content_bytes_served` | Bytes served by `/content` |
| `pool_items_published` | Items owners published to claim pools |
| `pool_single_use_claims` | Claims that took a single-use item |
| `pool_fallback_claims` | Claims answered with the fallback |
| `queue_sends_accepted` | Sends accepted by capability queues |
| `storage_bytes_served` | Bytes served by `/cdn` |
| `feed_posts_stored` | Posts stored in feeds |
| `feed_reads_served` | Feed reads answered |

## Operator view

`GET /admin/node` returns a `traffic` block with every family, public and
operator-only, plus `earnings_sats`. It needs an operator key. The operator-only
families are:

| Group | Families |
|---|---|
| Mesh and overlay | `envelopes_relayed_private`, `messages_delivered_private`, `overlay_sends`, `gasp_sync_requests`, `remote_refusals`, `messages_forwarded`, `messages_forward_stale`, `advert_mints` |
| Payment | `paid_requests`, and `earnings_sats.<method>`, one figure in satoshis per payment method |
| Pools and queues | `pool_claims_refused`, `queue_sends_refused`, `feed_reads_refused` |
| Owner relay | `relays_sent`, `relays_refused`, `relays_allowance_refused`, `relays_host_limit_refused` |
| Web push | `push_sent`, `push_failed`, `push_subscriptions_dropped`, `push_shed`, `push_subscriptions_unreadable` |
| OHTTP | `ohttp_requests_decapsulated`, `ohttp_refused_content_type`, `ohttp_refused_request_too_large`, `ohttp_refused_rate_limited`, `ohttp_refused_key`, `ohttp_refused_decryption`, `ohttp_refused_binary_http`, `ohttp_refused_target`, `ohttp_refused_nested`, `ohttp_refused_stream`, `ohttp_refused_deadline`, `ohttp_refused_busy`, `ohttp_answers_too_large`, `ohttp_inner_failures`, `ohttp_response_failures` |

`messages_delivered_private` is the twin of `messages_delivered` for messages a
closed mesh or a private peer class handed to this node. They never count into
the public family, so opening a node later does not publish how much a closed
mesh carried. A total counted before this change stays in `messages_delivered`:
the node cannot tell which of those messages came from a closed mesh.

A refusal counter tells you how often a limit or a gate said no. It does not
say who asked.

## Turn the public view off

```sh
sudo anvil config set stats.public_traffic=false
```

The counters keep running and the operator view is unchanged. See
[Settings](settings.md).
