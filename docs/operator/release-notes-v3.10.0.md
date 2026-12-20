# Anvil v3.10.0 release notes

## What's new

- **Operator side-cars.** Anvil can forward requests under `/svc/<name>/` to
  loopback HTTP services the operator runs. Each entry can require mutual
  authentication, charge a fixed price or quote a per-request price, and
  appear in x402 discovery. Anvil signs the forwarded identity and payment
  receipt. A separate loopback listener provides a cursor-based event feed and
  scoped node calls when granted. A side-car can answer declared overlay
  lookups or narrow a declared topic's admission. A failed admission filter
  pauses sync for its bound topic. See the [side-car guide](sidecars.md).
- **Storage.** Operators can restrict upload and renewal by identity.
  Customers can pin an upload hash and replay an original paid success with
  the same payment and request within the reply window. BRC-105 payments above
  8 KiB can use negotiated multipart transport on upload and renewal.
  [Storage guide](storage.md).
- **Payment recovery.** An identical retry can claim an interrupted payment's
  remaining attempt once settlement is confirmed and the recovery record
  permits it. The node preserves payment refusals under replay capacity
  pressure and validates stored results independently during recovery.
  [Payment reference](../PAYMENTS.md#replaying-a-paid-result).
- **Mesh closure.** `mesh.closed = true` closes admission with an empty
  member roster. New gateway installs set it. Gateway peer CLI and admin
  operations use the same configured roster. [Peer classes](mesh-classes.md).
- **Gateway DNS.** `anvil gateway site dns` and
  `GET /admin/sites/{entry}/dns` show what a configured domain resolves to
  from the node, including its `_ordfs` TXT records and any matching node
  address. [Gateway guide](gateway.md#check-a-sites-dns).
- **Content misses.** Plain content misses and scoped refusals both return
  the neutral `404 content not found` response.
  [Content serving](content-serving.md#what-a-refused-request-gets).

## What's unchanged

Side-cars and their grants have no effect until configured. Existing clients
can keep using the same routes and payment headers. Existing mesh configs
keep their saved settings, and a non-empty `mesh.allowed_peers` still
implies closure. Storage admission defaults to `open` for BRC-31 callers
on nodes that already serve storage.

## Upgrade

Run the following on each node.

```sh
sudo anvil upgrade
```

Existing installations require no settings migration. Changes to
`mesh.closed`, `storage.allow` or `storage.allowed_identities` apply on
restart. Side-car registry edits take effect by live reload.

## Known limits

- The node publishes event subscriptions after starting the standalone mesh.
  A subscriber can miss mesh events received in the first moments after a restart.
- Configure side-cars by editing the registry file in the data directory.
  This release has no side-car admin API or CLI.
- A large storage payment must fit the node's transaction-structure limits
  (up to 10,000 transactions; an unconfirmed chain of roughly 7,000 or
  fewer). A wallet sends the payment before the node can check it.
- A side-car entry with `advertise: true` (the default) that can take payment
  appears in this node's x402 discovery whatever the mesh mode. Set
  `advertise: false` to keep it out.
