# Anvil v3.9.5 release notes

This release adds one thing: a way to stop selling storage without breaking any
term already paid for. It adds no new primitive family: draining is part of
content serving, and the [contract](../V4_CONTRACT.md) still names the families.

## Read before you upgrade

- A node on v3.9.4 may upgrade straight to v3.9.5. A node on an older release
  should read the notes of each release in between: everything in them is
  included here.
- Upgrade with `sudo anvil upgrade`, one run per box, as always.
- **A node with storage off but files still owed now serves them.** If
  `storage.enabled = false` and the data directory still holds a storage store
  with unexpired files, the node opens the store in draining mode (below). The
  files are served until they expire, and nothing new is accepted. A node that
  never ran storage is unchanged: no storage directory is created.

## Added

- **Storage draining.** The new key `storage.draining` (default `false`)
  applies at once, with no restart. `PATCH /admin/settings` applies it before
  the response returns. `sudo anvil config set storage.draining=true` is picked
  up within about five seconds. While draining:
  - `POST /quote` answers 200 with the error body `ERR_STORAGE_DRAINING`.
  - `POST /upload`, operator upload, operator pull and `POST /renew` answer 403
    with `ERR_STORAGE_DRAINING`. The check runs before any charge, so a refused
    request is never charged, and a request that passed the check is never
    refused later.
  - `PUT /put` still completes an upload reserved before draining began.
  - `GET /cdn/{objectID}` (with Range), `/find` and `/list` keep serving each
    file until its paid term ends. Expiry, operator delete, the hash blocklist
    and advert retries work as before.

  Setting the key back to `false` resumes sales.
- **Three storage states.** Storage is `on`, `draining` or `off`. It is
  draining when `storage.draining = true`, or when storage is disabled but
  unexpired files remain. It is off once storage is disabled and no unexpired
  file remains.
- **Service state in discovery.** Every service entry in `/.well-known/anvil`
  now carries `state`: `on`, `draining` or `off`. A draining storage service
  shows `enabled: false`, `state: "draining"` and its read route only, with no
  sale terms. The x402 discovery list drops `/upload` and `/renew` while
  storage drains.
- **Drain status for the operator.** `GET /admin/storage` and
  `anvil storage status` add `draining`, `draining_reason` (`setting` or
  `disabled_with_files`) and `last_expiry`. These stay operator-only. Doctor
  adds an informational `storage.draining` check with the file count and the
  last expiry.

## How to stop selling storage

1. Set `storage.draining = true`.
2. Leave the daemon running through the upload window (60 minutes by default).
   A restart drops upload reservations that were never used.
3. Watch `anvil storage status` until the file count reaches zero.
4. Set `storage.enabled = false` and restart.

If you disable storage while files are still owed, the node keeps serving them
in draining mode until they expire. See [Storage](storage.md#stopping-storage).

## Docs

- **Terms URL.** A node can publish its terms with a custom capability:
  `[[capabilities.custom]]` with `type = "terms"` and `url = ...`.
  `PATCH /admin/settings` replaces the whole `capabilities.custom` list, so
  send every entry you want to keep. See [Settings](settings.md).
- **Go SDK certificate handshake.** The [API reference](../API_REFERENCE.md)
  now says which Go SDK versions accept the node's empty handshake reply
  (v1.7.9 does; v1.7.8 treats it as an error). Go clients that use certificate
  admission need go-sdk v1.7.9 or later.
- **Proofs and `/content`.** A BEEF posted to `/broadcast` is checked against
  the node's headers and kept for `GET /tx/{txid}/beef`. `/content` does not
  read that cache. See [Content sources](content-sources.md).

## Config keys added

The key is in [Settings](settings.md).

| Key | Default | Applies | Meaning |
|---|---|---|---|
| `storage.draining` | `false` | now | Refuses new files and renewals with `ERR_STORAGE_DRAINING` while continuing reads for files already paid for. |

## Known limits

- **Upload reservations are kept in memory.** A restart drops a reservation
  that was issued but never used, as before. Wait out the upload window before
  restarting a draining node.
- **No refunds.** A payment buys one attempt, as before. Draining refuses
  before charging; it never refunds.
- **Only storage drains.** No other service has a draining state.
- **Restart after the last file expires.** When storage was disabled with files
  still owed, storage reports off once the last one expires, but the store
  stays open until the next restart closes it.
