# Storage host

A node can rent out disk to hold files for admitted callers. Each file
is kept until its retention ends, then deleted. Files are addressed by their
content hash (a UHRP URL), served at `/cdn/{objectID}` by a random object ID,
and advertised on the `tm_uhrp` overlay topic. Nothing about a stored file
crosses the mesh.

Storage is off by default. The node does not read what it stores, and it does
not copy files to other operators. An application that wants copies uploads to
more than one host.

For every key and default see [Settings](settings.md#v391-storage-keys). For
every route and code see the [API reference](../API_REFERENCE.md#storage-host).

## What you need before you turn it on

- A public HTTPS `node.public_url`. A settings write that enables storage is
  refused without one, and a node that already has storage on but no HTTPS URL
  boots with uploads unavailable and `anvil doctor` warns
  (`storage.public_url_missing`).
- A funded node wallet. Every initial advert and every renewal spends a
  1-satoshi output plus its mining fee, from the wallet's `default` pot.
  Without a node wallet, `POST /upload` and `POST /renew` are not served, and
  neither are `GET /find` and `GET /list` or the BRC-31 handshake they need:
  all five answer `503 ERR_BRC31_UNAVAILABLE` (with CORS headers, so a browser
  page can read the refusal), and the service listing does not name them. Files
  already stored are still served from `/cdn`.
- Disk. `storage.max_bytes` is the most the stored files and the open upload
  reservations may hold together. It must not exceed the data directory's
  free disk plus the bytes already stored; the node refuses a larger value at
  install, `--set`, `anvil config set` and `PATCH /admin/settings`.

## Turn it on

```sh
sudo anvil config set storage.max_bytes=107374182400   # 100 GiB
sudo anvil config set storage.enabled=true
```

Set `storage.max_bytes` first because each assignment validates the whole config, and enabling storage requires a positive capacity.

The keys apply after the node restarts. Restart it the way you restart any
other change (see [Install](install.md)).

The guided install asks whether to rent out storage and how much, and
suggests half the free disk. An unattended install, or one whose `--set` names
a storage key, asks nothing.

Lowering `storage.max_bytes` refuses new uploads. It never deletes a file
before it expires. At or under `storage.min_free_bytes` (5 GiB by default) every
upload is refused, whatever the cap says.

## Who may store

Set `storage.allow` to control uploads and renewals.

- `open` (default) admits any BRC-31-authenticated identity.
- `operator` admits the operator key or token. There are no customer payment offers for storage.
- `listed` admits the operator and the BRC-31 identities in `storage.allowed_identities`.
  Enter their 33-byte compressed public keys in hex. An empty list admits only the operator.

Set either key with `anvil config set` or `PATCH /admin/settings`, then
restart the node. Read both settings back with `GET /admin/settings`.
`anvil storage status` and `anvil doctor` show the active mode. The
allowlist is private. A refused identity gets 403 `ERR_STORAGE_NOT_ALLOWED`
before any payment or reservation. `POST /quote` remains public.

Storage uses the same access rules as `relay.allow` with its own allowlist.
An operator-only policy suppresses customer storage payment offers. Discovery
and doctor use the same payment-availability checks.

## Stopping storage

Set `storage.draining = true` to stop new files and renewals without breaking
terms already paid for. `POST /quote` returns `ERR_STORAGE_DRAINING`; upload,
pull and renew return 403 with that code. Existing `/cdn`, `/find` and `/list`
reads continue until each file expires. Check `anvil storage status` for the
file count and last expiry, then restart with `storage.enabled = false` after
the count reaches zero. If storage is disabled while unexpired files remain,
the node automatically keeps the store open in draining mode until they expire.

## Prices

`storage.price_per_gb_month_sats` is what the node charges for `/upload` and
`/renew`, and what `POST /quote` answers. The default is `100000` satoshis per
gigabyte per 30 days. The price is bytes times retention, rounded up, and never
below the advert floor: the mining fee for the advert plus its 1-satoshi
output. The floor replaces any `api.endpoint_prices` entry for those two
routes.

- A caller pays with BRC-105 on `/upload` and `/renew`. `PUT /put` is not
  priced: the `/upload` answer authorizes it.
- A payment buys one authorization. If the `PUT` never comes, or fails, the
  node keeps the payment.
- `0` is a subsidy. Admitted callers then upload and renew
  free, and you pay every advert. `anvil doctor` notes it as
  `storage.price_zero`. It is never a warning.
- The operator is never charged. `anvil storage put` and the admin routes skip
  the challenge.

## Retry a paid upload or renewal

If the reply is lost, resend the same settled payment with the same method,
path, exact request payload and authenticated identity. Keep the payment's
scheme-specific identifiers. Anvil checks current storage admission and the
hash blocklist before returning the original success and receipt without
charging again. The upload window lasts until the original reservation
expires. The renewal window is one hour. Storage must still be active and
accepting writes.

An unused paid upload reservation keeps its expiry and optional hash pin
across restart. A successful `PUT /put` retires the reservation. A replay can
still return the original reply within its window, with no new space hold.
To pin a customer upload, set `sha256` to the file's 64-digit hexadecimal
SHA-256 in the `/upload` JSON. A mismatched PUT gets 400
`ERR_HASH_MISMATCH`; the client can retry with the correct file before expiry.

If the payment was interrupted before service, its identical retry can claim
the one paid attempt once the node confirms settlement. While confirmation is
pending, keep retrying with the same payment and honor `Retry-After` when
present. After the node uses the payment, a matching retained success is
replayed within its window. The normal used-payment refusal applies when
there is no remaining attempt or matching stored result. See [payment
recovery and result replay](../PAYMENTS.md#replaying-a-paid-result).

## Large payments by multipart

`POST /upload` and `POST /renew` accept large BRC-105 payments via BRC-118,
as does every other paid route with a request body (`POST /broadcast`,
`POST /data`, `/relay/q`, `POST /q/{id}` and authenticated side-cars). Their
402 challenges expose `X-BSV-Payment-Transports: header, multipart` to CORS
clients. The paid `GET` reads use header-only payment.

When the payment JSON exceeds 8 KiB, an eligible client sends a signed
`multipart/form-data` retry with two parts. Send `x-bsv-payment` first as
`application/json`, then `body` with the unchanged original payload and its
own Content-Type. Each part starts with canonical `Content-Disposition`
then `Content-Type` headers. The signature covers the whole request.
`@bsv/sdk` 4.1.1 `AuthFetch` handles this automatically.

The payment part is limited to 4,194,304 bytes and the full wire body to
7,340,032 bytes. The original storage payload still has its usual limit.
The header transport keeps its 256 KiB cap. A malformed form or a form sent
with a payment header gets 400 `ERR_MALFORMED_PAYMENT`. An oversized payment
part gets 431 with the same code. An oversized body gets 413. A busy node
returns 503 with `Retry-After`.

Before quoting a storage payment, the node checks that it can record one more
payment: a free slot in its payment recovery store, and room for one full
recovery record above the storage free-space floor. Otherwise it answers 503
`ERR_PAYMENT_RECORDING` with `Retry-After` and quotes nothing. A paid request
that is interrupted before its answer keeps a recovery record so its
identical retry can be served. A large payment's record can reach about
4 MiB, the store holds at most 256 records, and an unserved record is
retired 15 minutes after its payment is recorded. Allow for about 1.3 GiB of
recovery records on a node that takes large payments.

See [BRC-118 framing and responses](../PAYMENTS.md#large-brc-105-payments).

## Daily work

```sh
sudo anvil storage status            # cap, used, reserved, free disk, file count, pending adverts
sudo anvil storage files             # every stored file: uploader, size, type, expiry
sudo anvil storage put FILE --retention 1440
```

`storage put` hashes the file, asks `POST /admin/storage/upload` for an
authorized URL, and streams the bytes to `PUT /put`. The node refuses the
upload if the streamed SHA-256 differs from the declared one.

Each advert is stored before it is submitted and retried with backoff after a
restart, so a stop in the middle loses nothing. Expired files are unlinked
before their record is dropped.

## Take a file down

```sh
sudo anvil storage delete OBJECT_ID_OR_UHRP_URL
sudo anvil storage block SHA256           # refuse this content hash from now on
sudo anvil storage block SHA256 --delete  # and delete every stored match
sudo anvil storage unblock SHA256
sudo anvil storage blocklist
```

A takedown writes a durable marker first. The marker hides the file from
`/cdn`, `/find`, `/list` and the retry pass. Then the node revokes every
advert output its wallet holds for that file, and removes the bytes last. A
stop in the middle resumes after restart. The blocklist is a file in the data
directory, written atomically with private modes. It covers storage only. It
does not cover `/content`.

The node wallet may list a tagged advert output for a file but fail to return
that output's transaction. The node then cannot tell whether the output is the
file's advert, so it treats the lookup as inconclusive and does not act on a
guess: it keeps the file and its bytes. The request that met it (an upload, a
renewal or a takedown) answers HTTP 500, and the node logs a Warn line,
`storage request failed`, naming the operation. The background advert pass
then retries the file's advert, and its takedown if one is marked, with
backoff: 1 s, doubling up to 1 min. That pass writes no log line of its own.
It does not repeat a renewal: the renewal that met the lookup built no
transaction. While a takedown waits, the file is not
served: its marker already hides it from `/cdn`, `/find` and `/list`, but the
bytes stay on disk until the takedown completes. No doctor row or admin field
shows the retry. The `pending adverts` count in `anvil storage status` covers
only files whose advert transaction is waiting to be admitted.

If the blocklist file is corrupt, uploads and pulls are refused and `anvil
doctor` fails `storage.blocklist`. Reads and takedowns keep working. While the
file failed to load, `block` and `unblock` answer 503
`ERR_BLOCKLIST_UNAVAILABLE`: fix or remove the file first.

## Pull a file by its hash

```sh
sudo anvil storage pull https://files.example.com/a.bin --sha256 HEX --retention 1440
```

The node fetches through the public-address-only network path. The source must
be HTTPS, may not redirect, and may not resolve to a private address. The node
reserves the capacity before it reads the body, enforces
`storage.max_object_bytes`, and commits only if the streamed hash matches. A
successful pull uses the same advert path as an upload.

## Doctor rows

| Row | Meaning |
|---|---|
| `storage.cap_exceeds_disk` | `storage.max_bytes` is more than free disk plus stored bytes |
| `storage.floor_reached` | free disk less open reservations is at or under the floor |
| `storage.public_url_missing` | storage is on but `node.public_url` is not an HTTPS base URL |
| `storage.blocklist` | fails when the hash blocklist cannot be read |
| `storage.draining` | informational; shows the drain state, files and last expiry |
| `storage.price_zero` | informational; shows the price, and notes a subsidy at `0` |

## What the node logs

Storage logs follow the general rule: route, status, reason, counts and sizes,
and a client address only if `log.client_addresses` allows it. The one public counter is `storage_bytes_served`. See [Logging policy](../LOGGING_POLICY.md) and
[Counters](counters.md).
