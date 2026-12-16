# Anvil v3.9.8 release notes

This release fixes how the node wallet derives invoice addresses, ties the
`/explorer` and `/app/{name}` redirects to known catalog publishers, moves an
old explorer fallback to the current release default, and lets the storage
and box commands read the node's env file. It adds no new primitive family;
the [contract](../V4_CONTRACT.md) still names the families.

## Read before you upgrade

- A node on v3.9.7 may upgrade straight to v3.9.8. A node on an older release
  should read the notes of each release in between: everything in them is
  included here.
- Upgrade with `sudo anvil upgrade`, one run per box, as always.
- **Check your old invoice addresses for funds** (see Security below). After
  the upgrade, `GET /wallet/invoice/{id}` marks an invoice made by an earlier
  release with `"legacy": true` and a `warning`. Move any funds still at such
  an address, and send no new payment to it.
- **`/explorer` follows only the release's explorer publisher.** Before, it
  followed the newest `anvil:catalog` listing named "Anvil Explorer" from any
  signer. It now follows only the key in `api.explorer_publisher` and falls
  back to `api.explorer_origin` when that key has no listing. To follow a
  different publisher, set `api.explorer_publisher` to its key.
- **`/app/{name}` can answer 409.** When two or more publishers in the window
  use the same app name and no pin is set for it, the route answers 409
  `ERR_APP_NAME_AMBIGUOUS` with the candidates instead of redirecting to the
  newest. Pin the name with `api.app_publishers`, or link with
  `?publisher=<key>`.
- **The previous release's explorer origin follows the release.** A node whose
  `api.explorer_origin` still holds the origin an earlier installer wrote
  (`ce158720…756a_0`) now uses the current default (`e65aaf42…d9e1_0`). Any
  other value, and an empty value, are kept as set.

## Security

- **Invoice addresses use the node's own receiving key.** `POST
  /wallet/invoice` derived its address as the payer's side of a BRC-42
  derivation instead of the recipient's. With the default counterparty
  (`anyone`), anyone who knows the node's public identity key could compute
  the address's private key; with a payer counterparty, the payer could spend
  it and the node could not. New invoices use the node's BRC-42 receiving key,
  and the wallet scan imports their payments into the `earnings` basket, where
  `anvil wallet withdraw` can move them. Invoices made by an earlier release
  keep their stored address for reference only; they are marked legacy, the
  scan doesn't import their payments, and Anvil has no built-in sweep for
  them. Move any funds there with a key you control, and issue a new invoice
  for future payments.
- **`/explorer` and `/app/{name}` no longer follow any signer** (above). An
  operator who opens `/explorer` on their own node reaches only the configured
  publisher's listing or the configured fallback origin.

## Added

- **Catalog publisher pins.** `api.explorer_publisher` (default: the release's
  explorer publisher key) pins the reserved "Anvil Explorer" name;
  `api.app_publishers` pins any other name as `<name>=<compressed public key
  hex>`. Names are case-insensitive and must be unique; signer keys compare in
  compressed form. Both routes read the newest 100 public `anvil:catalog`
  envelopes. A publisher's newer private durable listing that replaces its
  older public one counts as a withdrawal.
- **`?publisher=<compressed public key hex>` on `/app/{name}`** selects one
  publisher and redirects (302). A malformed key answers 400; a publisher with
  no matching listing, or one that differs from a configured pin, answers 404.
- **Doctor names each unfundable coin.** When `wallet.funding` warns, it now
  lists each legacy scanned coin with its state: unspent at the identity
  address (the next scan sweeps it), spent on chain (the next scan removes the
  record), unspent at another address the wallet can't sign for (operator
  action needed), or unresolved. The data comes from the operator-only
  `GET /wallet/summary?funding=details`, which adds `legacy_scans` (at most 20
  entries).

## Fixed

- **A scanned wallet record whose coin is already spent is removed.** A coin
  that an early scanner recorded, but that was spent elsewhere, stayed in the
  wallet as `unfundable` forever. The wallet scan now removes such a record
  once a provider reports the spend and the spending transaction's merkle
  proof checks against the node's own headers. An unproven or unmined spend
  leaves the record in place, and so does a scan that can't confirm the
  spend (see Known limits); a later scan tries again.
- **`anvil storage …` and `anvil box …` read `<config>.env`.** On a node whose
  operator token comes from the WIF in the env file (such as a node made by
  the installer), these commands failed with `api.auth_token is not set`. They now load
  the env file first, like `anvil token`, `doctor` and `wallet`.
- **Storage guide order.** [Storage](storage.md) sets `storage.max_bytes`
  before `storage.enabled`; the other order fails because each `config set`
  validates the whole config.

## Docs

- [Mesh peering](../MESH_PEERING.md) explains how a closed network counts its
  nodes in the public mesh census.
- The [API reference](../API_REFERENCE.md) documents `GET
  /wallet/invoice/{id}`, the catalog redirect rules, and the address form of
  `POST /wallet/scan` (`{"address":"<invoice address>"}`, also
  `anvil wallet scan --address`). The automatic scan now covers new invoice
  addresses too, and a pass stops at the first address whose UTXO listing
  fails, so scan an invoice address by hand after a failed pass.

## Config keys added

The keys are in [Settings](settings.md).

| Key | Default | Applies | Meaning |
|---|---|---|---|
| `api.explorer_publisher` | release publisher key | restart | Compressed public key in hex for the "Anvil Explorer" catalog name. `""` turns the pin off and skips the catalog lookup for that name. |
| `api.app_publishers` | `[]` | restart | Pins other app names to publishers, each as `<name>=<compressed public key hex>`. |

`api.explorer_origin` keeps its meaning; a value equal to a previous release
default now follows the current default.

## Known limits

- **Removing a stale scanned record needs WhatsOnChain to answer.** The
  merkle-proof step finds the spending transaction's block through ARC and
  WhatsOnChain, and ARC doesn't know an older transaction it didn't
  broadcast. While WhatsOnChain is rate-limiting the node, the record stays
  and a later scan (every 30 minutes) removes it. The record is never removed
  without a proof, and funding never uses it either way.

- **With `gateway.index_max_origins = 1`, the explorer fallback can take the
  slot.** In scoped content mode the effective fallback origin joins the
  allowlist ahead of tracked and gateway roots.
- **`?publisher=` applies to `/app/{name}` only.** On `/explorer` a bad query
  falls back or answers 404 when the catalog query fails, where
  `/app/{name}` answers 500 `catalog query failed`.
- **A pinned name with no listing in the window** parses up to 100 envelope
  keys per request (about 1.6 ms), bounded by the window.
