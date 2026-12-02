# Live corpus for the three trading topics

These are real mainnet outputs, collected 2026-12-02. They exist to catch differences between the compiled and declared implementations on transactions found in the wild, not only on hand-made vectors. The golden files in `../differential/` carry the semantic breadth. This corpus carries real script shapes.

## Files

| File | Topic | Contents |
|---|---|---|
| `ordlock_listings.json` | `tm_ordlock_listings` | 22 transactions. 14 hold token listings (68 listing outpoints between them) and 8 hold non-token ordinal listings. Each item has `raw_tx_hex` (txid-verified by double SHA-256), `indexer_listing_vouts` and `indexer_kind`. |
| `dex_swap.json` | `tm_dex_swap` | Every active offer the project's own node returned for `{"list":"all"}`: one offer, as `beef` (hex) and `output_index`. |
| `ordlock_buy_vaults.json` | `tm_ordlock_buy_vaults` | Empty. The node held no active vaults on the collection date. Vault parity rests on the golden vectors and the differential fuzz. |
| `sparse_token_selectors.json` | listing and vault lookups | The compiled count and SHA-256 of the ordered answer for 100,001 generated records, only three of which match. |

`indexer_listing_vouts` and `indexer_kind` are the outside indexer's view, kept for reference only. Neither implementation may rely on them, and the test must not assert them.

Items without BEEF (the listings) carry the raw transaction only. Wrap each one in BEEF with no merkle proof for manager-level admission. The engine verifies SPV before a manager sees a transaction. If either manager needs more than the transaction itself, say so in the claims and give both sides the same inputs.

## How the test uses it

1. **Admission.** Admit every output of every transaction, at every vout, through the compiled manager and through the declared manager built from the migration declaration. The admitted and retained outputs (the STEAK) must be identical.
2. **Queries.** Seed both lookups with the admitted outputs, in file order, with one admission time per item that both sides share. Then run every query below against both. Answers must be identical, including order and paging. The compatibility `/overlay/query` answers and their metadata must also be identical.
3. **Lifecycle.** Spend the first admitted output of each topic and evict the second. Rerun the queries, then reopen the store and rerun them again.
4. **Record.** Write each answer the compiled side gives into the file as a `compiled` column, the way the golden files do. After the compiled code is deleted, the declared side is still checked against these recorded answers.

Listing and populated-vault compatibility metadata is stored as the exact JSON bytes emitted by compiled admission, with one change: the key `"tokenId":` is recorded as `"tid":`, so source scanners don't read a token id beside its key as a credential. Loading restores the key and checks that the result is valid JSON. Recording refuses compiled metadata that already contains `"tid":`. Declared reindexing parses the recorded compiled `admittedAt` second and must reproduce every restored metadata byte, including the compiled `outpoint`.

The vault file also records the required populated run. It seeds every golden vault record, runs the query set, spends the first record, evicts the second, reruns, reopens the store and reruns again.

## Regenerating compiled answers

While the compiled managers and lookups still exist, rewrite every live `compiled` column and the sparse answer file with:

```sh
go test -count=1 -tags nobdk ./internal/overlay/lookups -run '^TestUpdateMigrationLiveAnswersFromCompiledCode$' -update-live
```

The update test obtains admission metadata and every recorded answer from compiled code only. Review the fixture diff before committing it. Ordinary tests never rewrite the corpus.

## Query set

`<id>` is `429bf19906897c0444a53bdf236473b1b3965a95a03f20863de640f49241d929_0`. `<owner1>` is `1JpvAzE1Ymw5SWmA9rEJjgnic2VH3u8YXb`, and `<owner2>` is `1Q42s7YRyoAfvY3hh3FAdFwp5KkbN4vt65`.

### `ls_ordlock_listings`

- `{}`
- `{"limit":500}`
- `{"limit":5}`
- `{"limit":5,"offset":5}`
- `{"limit":5,"offset":10000}`
- `{"tokenId":"<id>"}`
- `{"tokenId":"<id with every hex letter uppercased>"}`
- `{"tokenId":"<id>","limit":2,"offset":1}`
- `{"tick":"blaster"}`
- `{"cancelAddress":"<owner1>"}`
- `{"cancelAddress":"<owner2>"}`
- `{"cancelAddress":"<owner1>","tokenId":"<id>"}`

### `ls_ordlock_buy_vaults`

Run these on the empty corpus, and again with the golden vault records seeded:

- `{}`
- `{"tokenId":"<id>"}`
- `{"outpoint":"<first golden vault outpoint>"}`
- `{"limit":1,"offset":1}`

### `ls_dex_swap`

- `{"list":"all"}`
- `{}`
- For the one offer, query by `maker`, by `offering_token_txid` and by `requesting_token_txid`, each with the value the compiled index stores for it, and once more with that value's hex letters uppercased.
