# Claim pools

A claim pool is a set of opaque items an owner publishes on this node and
other people claim. Anvil stores and returns the bytes without interpreting
them, except for the P2PKH shape check on an active toll pool described below.
A pool holds many single-use items and at most one reusable fallback.

- A claim that presents a capability of one of the owner's queues takes one
  single-use item. The queue must be live, in capability mode and not
  suspended. A secure-on-first-use queue never qualifies, bound or not yet
  bound: the claim route carries no signature to check the bound key against,
  so its bare secret gets the same answer as no capability. No item is
  returned twice, even with concurrent claims or a crash between steps: the
  take is written to disk before the item is answered, so it survives a host
  crash too.
- Every other claim (no capability, an invalid one, a capability for another
  owner's queue, or no single-use item left) gets the fallback.
- A claim whose capability is invalid gets exactly the same answer as a claim
  with none, so a claim never shows whether a capability is valid.

Pools are on and off with `capbox.enabled`, share the queue store, and never
leave this node: nothing about a pool crosses the mesh. The limits are the
`capbox.pool*` keys in [settings.md](settings.md).

## Claim

`POST /pool/{id}/claim`: public, no login, no body. The capability, when there
is one, is the queue secret in the `X-Anvil-Capability` header, as for
`POST /q/{id}`. The route answers the CORS preflight.

A success is `200 {"status":"success","item":"<base64>"}`. The answers that are
not a success:

| Status | Code | Meaning |
|---|---|---|
| 404 | `ERR_POOL_REFUSED` | The pool is unknown, malformed, suspended, or its owner is suspended. One fixed body for all four. |
| 404 | `ERR_POOL_EMPTY` | Nothing to claim: no single-use item for this claim and no fallback. One fixed body. |
| 429 | `ERR_RATE_LIMITED` | Too many claims for the pool or from this client. Retry after the `Retry-After` seconds. |
| 404 | `ERR_QUEUES_DISABLED` | `capbox.enabled` is off. |

The client address reaches the limiter as an in-memory key. It is never
stored, logged or put in a counter. An IPv4 address is counted alone; an IPv6
address is counted with the rest of its /64. Behind a reverse proxy, set
`api.trust_proxy`, or every claim shares one address and its limit.
`Retry-After` is the whole seconds until the limiter has room again, at least 1.

## Paid-queue toll pools

A paid queue may name one of its owner's pools as `toll_pool_id` and set a
positive `toll_sats`. That pool's single-use items become locking scripts for
quotes. Once attached, `/pools/publish` accepts only standard P2PKH locking
scripts (at most 100 bytes), none repeating another item of the batch or one
the pool already holds; attaching a pool also checks every item already in it,
including that no two are the same. The reusable fallback is never used for a toll. When no single-use item is
left, quoting stops with `ERR_TOLL_POOL_EMPTY`.

The owner creates each script and keeps its derivation data locally. The node
holds only the public locking script; it never receives or derives the
spending key and never internalizes the toll output. For an anonymous BRC-29
wallet payment, derive the script with the SDK `AnyoneKey` as sender and retain
the prefix and suffix. After the node admits the transaction, the owner gives
the Atomic BEEF and those retained values to its own go-wallet-toolbox wallet:

```go
_, anyone := wallet.AnyoneKey()
keyID := brc29.KeyID{
    DerivationPrefix: base64.StdEncoding.EncodeToString(prefix),
    DerivationSuffix: base64.StdEncoding.EncodeToString(suffix),
}
lockingScript, _ := brc29.LockForSelf(
    brc29.PubHex(anyone.ToDERHex()), keyID, ownerKeyDeriver,
)
// Publish []byte(*lockingScript); retain prefix and suffix outside the node.

result, err := ownerWallet.InternalizeAction(ctx, wallet.InternalizeActionArgs{
    Tx: admittedAtomicBEEF,
    Outputs: []wallet.InternalizeOutput{{
        OutputIndex: tollVout,
        Protocol: wallet.InternalizeProtocolWalletPayment,
        PaymentRemittance: &wallet.Payment{
            DerivationPrefix: prefix, DerivationSuffix: suffix,
            SenderIdentityKey: anyone,
        },
    }},
    Description: "Queue owner toll",
}, originator)
```

The quote's script is removed in the same synced batch that stores the quote
binding. Expired and used bindings are never recycled. The queue owner sees
the pool item count fall through `/pools/list`.

## Owner routes

All owner routes are `POST` with a JSON body over BRC-31, and the owner is the
authenticated identity. Another identity gets `ERR_POOL_NOT_FOUND` for a pool
it does not own. Items travel as base64.

| Route | Body | Answer |
|---|---|---|
| `/pools/create` | `{}` | `{"pool":{"id":...}}` |
| `/pools/publish` | `{"pool":id,"items":[base64,...]}` | `{"item_ids":[...]}`. All or none. |
| `/pools/list` | `{}` or `{"pool":id}` | The owner's pools with item counts, or one pool with its item IDs. Never item content. |
| `/pools/remove` | `{"pool":id,"item":itemId}` | `{"removed":true}` |
| `/pools/delete` | `{"pool":id}` | `{"deleted":true}` with its items and fallback |
| `/pools/fallback` | `{"pool":id,"item":base64}` or `{"pool":id,"clear":true}` | `{"fallback":bool}` |

Owner route errors:

| Status | Code | Meaning |
|---|---|---|
| 404 | `ERR_POOL_NOT_FOUND` | No pool or item with that ID belongs to this identity. |
| 429 | `ERR_POOL_LIMIT` | The identity holds `capbox.pools_per_owner` pools. |
| 403 | `ERR_SENDER_CERTIFICATE_REQUIRED` | On create: this node requires a sender certificate and the identity has none. |
| 429 | `ERR_POOL_FULL` | The batch would pass `capbox.pool_max_items` or the identity's `capbox.pool_owner_max_bytes`. Nothing was added. |
| 429 | `ERR_POOL_STORE_FULL` | The batch would pass the node's `capbox.pool_max_store_bytes`. Nothing was added. |
| 400 | `ERR_INVALID_POOL_ITEM` | An item is empty, not base64, or over `capbox.pool_max_item_bytes`. |
| 400 | `ERR_TOLL_SCRIPT_INVALID` | A pool used by a paid queue received an item that is not a standard P2PKH locking script, or that repeats another item. |
| 400 | `ERR_INVALID_POOL_REQUEST` | The body is not a valid pool request. |
| 403 | `ERR_OWNER_SUSPENDED` | The operator suspended this identity's boxes; see `anvil box suspend`. |

## Operator suspension

`anvil box suspend -owner <key>` (and `POST /admin/boxes/suspend`) also
suspends the owner's pools. A suspended owner's pools refuse every claim with
`ERR_POOL_REFUSED` and refuse new pools, publishes and new fallbacks. The owner
can still list, remove, clear the fallback and delete. `anvil box resume -owner
<key>` lifts it.

An abuse report that carries only a pool ID can be acted on directly.
`anvil box info -pool <id>` (and `GET /admin/boxes?pool=<id>`) shows the pool's
owner, item count and bytes, never an item. `anvil box suspend -pool <id>` (and
`POST /admin/boxes/suspend` with `{"pool":id}`) refuses that one pool's claims
with `ERR_POOL_REFUSED`, as for an unknown pool, and refuses its publishes and
new fallbacks with `ERR_POOL_NOT_FOUND`. `anvil box resume -pool <id>` lifts it.
These routes are operator-only.

## Counters

The public traffic counters `pool_items_published`, `pool_single_use_claims`
and `pool_fallback_claims` are totals only. `pool_claims_refused` is
operator-only. No counter carries a pool, an owner or a client.
