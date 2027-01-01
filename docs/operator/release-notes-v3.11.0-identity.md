## Identity index upgrade and rollback

The upgrade checks stored identity outputs and converts their lookup records.
The converted records and their compatibility indexes remain readable by
v3.10.3.

During a rollback, v3.10.3 ignores the withhold, outpoint tombstone, and
revelation evidence keys (`wth`, `gone`, `rid`, `rvo`, and `rgone`). It can
serve withheld, revoked, or tombstoned outputs again, including a record it
reinserts alongside a withhold mark. On return to v3.11.0, lookup hides the
record immediately and the boot sweep removes it.

Running `anvil topic prune tm_identity` under v3.10.3 permanently revokes every
pruned revelation on return to v3.11.0. The node withholds remaining copies
and refuses later re-sync or re-publication of those certificates. Restore a
data directory backup taken before the prune to recover them.

Records created during the rollback are converted with fresh admission times
on return and lose their rollback-window order. If v3.10.3 fully deletes a
rollback-only v1 record and its output, no evidence survives to promote and no
tombstone is recorded. A retained spent output with readable evidence can
produce a revelation tombstone on return.
