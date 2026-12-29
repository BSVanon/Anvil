# Declaring a topic

A declaration is a JSON file in a node's data directory. It tells that node how
to admit outputs and answer lookups for one topic-manager and lookup-service
pair. It is transport configuration, not application code. The node reads it
at restart, alongside the built-in topics.

Put a file named `<manager>.json` in `<node.data_dir>/topics/`. The filename
and `manager` must agree. The node reads direct regular files only; it does not
follow a symlink or recurse into a directory.

The [complete lookup answer API](API_REFERENCE.md#complete-lookup-answers)
describes the HTTP opt-in for declared lookups, the paging-member conflict,
and how clients check completeness.

## Install and check

Check a file before installing it:

```text
sudo anvil topic check FILE
```

It prints `<manager> <sha256-fingerprint>` when the declaration is acceptable
with the current topics directory. Install and remove are root operations:

```text
sudo anvil topic add FILE
sudo anvil topic remove tm_example
sudo anvil topic list --json
```

The operator API has the same surface. `PUT /admin/topics/{manager}` takes the
raw JSON declaration, validates it before writing it, and returns
`fingerprint` and `restart_required`. `DELETE /admin/topics/{manager}` removes
the file and returns `restart_required`. `GET /admin/topics` reports the active
set, the on-disk set, boot refusals, and whether they differ. The admin
listing, `anvil topic list`, and doctor show the author-set `mode` when present
and `ship_advertisable` for the manager.

A validation refusal is HTTP 400 or a non-zero CLI exit. `code` is stable.
`message` is fixed text for the refusal category. The check operation preserves
the parser's message; an untyped operation error is `invalid` with
`declaration is invalid`. Parser categories include `invalid` for malformed
JSON and invalid grammar, `cap_exceeded` for a fixed cap, and
`unsupported_version` for a language-version error.

`location` appears only when the parser has a grammar path, such as
`admission.rules[0].captures[0].type`. It never appears for malformed JSON and
never contains a filename, path, decoder detail, or declaration value. These
are real `sudo anvil topic check` results:

```text
FATAL: invalid: invalid JSON object: value
FATAL: invalid: member_match must be exact or case_fold at member_match
```

## Complete, small examples

Each example has captures, an index, and a selector. Change the manager,
service, metadata, and rule before using one as a starting point.

```json
{
  "anvil_topic": 1,
  "manager": "tm_signed_note",
  "service": "ls_signed_note",
  "version": "1.0.0",
  "documentation": "A signed note.",
  "metadata": {"name": "Signed note", "shortDescription": "A signed note"},
  "admission": {"scan": "all_outputs", "rules": [{
    "name": "signed_note",
    "script": {"pushdrop": {"fields_min": 3, "fields_max": 3}},
    "captures": {
      "public_key": {"from": {"field": 0}, "type": "pubkey", "len": 33},
      "message": {"from": {"field": 1}, "type": "bytes"},
      "signature": {"from": {"field": -1}, "type": "bytes"}
    },
    "checks": [{"op": "brc42_signature", "protocol": {"literal": [2, "signed note"]}, "key_id": {"str": "1"}, "counterparty": {"capture": "public_key"}, "data": {"fields": [0, -1]}, "signature": "signature", "derived_key_equals_locking_key": true}],
    "admit": {"output": "self"}
  }], "spent_inputs": "remove"},
  "lookup": {"record": ["public_key", "message"], "indexes": [{"name": "by_public_key", "capture": "public_key", "mode": "exact"}], "selectors": [{"field": "public_key", "type": "string", "index": "by_public_key"}], "combine": "and", "require_selector": true, "exclusive": [], "order": {"mode": "admitted_desc"}, "legacy": {"metadata": "omit"}}
}
```

```json
{
  "anvil_topic": 1,
  "manager": "tm_key_value_record",
  "service": "ls_key_value_record",
  "version": "1.0.0",
  "documentation": "A key-value record.",
  "metadata": {"name": "Key-value record", "shortDescription": "A key-value record"},
  "admission": {"scan": "all_outputs", "rules": [{
    "name": "key_value",
    "script": {"op_return": {"safe": true, "fields_min": 2, "fields_max": 2}},
    "captures": {"key": {"from": {"field": 0}, "type": "bytes"}, "value": {"from": {"field": 1}, "type": "bytes"}},
    "checks": [],
    "admit": {"output": "self"}
  }], "spent_inputs": "remove"},
  "lookup": {"record": ["key", "value"], "indexes": [{"name": "by_key", "capture": "key", "mode": "exact"}], "selectors": [{"field": "key", "type": "string", "index": "by_key"}], "combine": "and", "require_selector": true, "exclusive": [], "order": {"mode": "primary_key"}, "legacy": {"metadata": "omit"}}
}
```

```json
{
  "anvil_topic": 1,
  "manager": "tm_token_owner",
  "service": "ls_token_owner",
  "version": "1.0.0",
  "documentation": "A token with an owner.",
  "metadata": {"name": "Token owner", "shortDescription": "A token with an owner"},
  "admission": {"scan": "all_outputs", "rules": [{
    "name": "token_owner",
    "script": {"op_return": {"safe": true, "fields_min": 2, "fields_max": 2}},
    "captures": {"token_id": {"from": {"field": 0}, "type": "bytes"}, "owner": {"from": {"field": 1}, "type": "pubkey", "len": 33}},
    "checks": [],
    "admit": {"output": "self"}
  }], "spent_inputs": "retain"},
  "lookup": {"record": ["token_id", "owner"], "indexes": [{"name": "by_token_id", "capture": "token_id", "mode": "exact"}, {"name": "by_owner", "capture": "owner", "mode": "exact"}], "selectors": [{"field": "token_id", "type": "string", "index": "by_token_id"}, {"field": "owner", "type": "string", "index": "by_owner"}], "combine": "and", "require_selector": true, "exclusive": [], "order": {"mode": "primary_key"}, "legacy": {"metadata": "omit"}}
}
```

## Grammar reference

The declaration is one UTF-8 JSON object. Duplicate or unknown members,
trailing JSON, and a nesting depth over 12 are refused. All JSON objects below
are strict: a listed member is the complete set of accepted members.

| Object and member | Type | Required / default | Meaning |
|---|---|---|---|
| top-level `anvil_topic` | integer | required; `1` | Declaration-language version. |
| `member_match` | `exact` or `case_fold` | optional; `exact` | JSON member matching for query members, typed records and paths. |
| `manager`, `service` | string | required | BRC-87 `tm_` / `ls_` names with lowercase letters, digits and single separating underscores. Anvil limits both to 235 bytes to fit the declaration's atomic-write filename. |
| `mode` | `strict` or `federated` | optional | The author's term from BRC-183, Using the Terms. Anvil defines the JSON member and leaves conformance to the author. Other values, including an empty string and `null`, are refused with `bad_mode`. |
| `version`, `documentation` | string | required | Non-empty; documentation is at most 16 KiB. |
| `metadata` | object | required | `name` and `shortDescription` are required strings of at most 256 bytes. Optional `version` is a non-empty string; optional `iconURL` and `informationURL` are absolute HTTPS URLs of at most 2,048 bytes. URLs are never fetched. |
| `admission` | object | required | Has `scan`, `rules`, and `spent_inputs`; `admit_on` and `max_tx_beef_bytes` are optional. |
| `admission.scan` | `all_outputs`, `first_match`, or `single_match` | required | Scan all matching outputs, stop after the first complete match, or scan every output and require exactly one output to match. |
| `admission.admit_on` | `local_mempool` or `network_accepted` | optional; `local_mempool` | Keep the ordinary local-admission boundary, or require a txid-bound accepted network status after the other topic checks. |
| `admission.max_tx_beef_bytes` | integer 1,024–67,108,864 | optional; no cap | Refuse a matching transaction when the stored V2 BEEF bytes charged to the topic exceed this value. Equality is admitted. |
| `admission.spent_inputs` | `remove` or `retain` | required | Whether an admitted spent input removes or retains its record. |
| `admission.rules` | array | required; 1–8 | Rules are tried in order. A rule name is `[a-z0-9_]{1,32}` and is unique. |

SHIP and SLAP admission in `go-overlay-discovery-services` v0.3.4
(`pkg/shared/admittance.go`, `pkg/utils/validation.go`) accepts names of at
most 50 bytes with lowercase letters and single separating underscores after
the prefix. Anvil skips ads outside that grammar and refuses those names in
`overlay.publish_topics`. A topic with such a manager name syncs only in
`[overlay] named_peers` mode, where Anvil pulls each hosted topic from each
named peer. In SHIP discovery and mesh scope the node finds peers through
SHIP records. No SHIP records can exist for this name, so the node gets no
sync peers for it and serves only outputs submitted directly to it.

Admission runs in this order after rule evaluation finds at least one match:
`single_match`, `max_tx_beef_bytes`, the node's existing declared-topic quota,
then `network_accepted`. A transaction with no matching output makes no network
request. `single_match` counts only outputs that satisfy a rule; ordinary
payment or change outputs that do not satisfy a rule do not count.

For a submit through Anvil's submit boundary, the authoritative size check runs
after stored inputs from every tagged topic have been merged into the final BEEF
and before the first new output is inserted. A refusal therefore stores no new
output for any topic in that submit. Internal canonical-engine paths that do not
carry Anvil's shared submit context still check the final charged bytes when the
capped topic reaches `InsertOutputs`; an earlier topic in that internal commit
order can already have stored its outputs before a later capped topic refuses.
The pinned engine marks already-stored consumed inputs spent before output
commit; a cap refusal does not roll back that spent marker, but it creates and
charges no output from the refused submit.

`network_accepted` is opt-in. Public submits synchronously ask the configured
broadcasters for this exact transaction, within 15 seconds or the remaining
submit deadline, whichever is shorter. A valid subject merkle proof accepted by
the node's chain tracker needs no broadcaster call. Historical GASP sync only
probes status and never relays the item. A status answer that is not accepted
skips that GASP item; if no configured endpoint answers, the page fails without
advancing its cursor so a later cycle retries it.

When one submit names several topics, a refusal by any one topic refuses the
whole submit, just as `topic_storage_full` does. The network walk is shared by
all matching `network_accepted` topics in that submit. A later submit is judged
again; refusals are not remembered.

Each rule has these required members: `name`, `script`, `captures`, `checks`,
and `admit`; `satoshis` is optional. `satoshis` is exactly
`{"eq":uint64}` or `{"min":uint64,"max":uint64}` (inclusive). `script`
selects exactly one form:

| Script form | Required members | Optional members and defaults |
|---|---|---|
| `pushdrop` | `fields_min`, `fields_max` | Both are 0–64 and bound decoded fields. |
| `op_return` | `safe`, `fields_min`, `fields_max` | `trailing` is `refuse` by default or `stop_at_nonpush`; `extra_fields` is `refuse` by default or `ignore`. |
| `template` | non-empty `parts` | `trailing` is `none` by default or `any`. A part selects exactly one: `hex` (non-empty lowercase hex), `push` or `raw` plus exactly `len` or `len_min` and `len_max`. `push` defaults to `encoding:"minimal"`; `encoding:"any"` is also allowed. A nested template may additionally use `varint_push` with the same length form. |

`captures` is an ordered object from capture name to a capture. Names are
`[a-z][a-z0-9_]{0,31}`. A capture has required `from` and `type`; optional
`len`, `len_min`, `len_max`, `optional` (false), `default`, `normalize`
(`none`), `leading_zeros`, and `fields`. `type` is one of `bytes`,
`utf8`, `hex`, `pubkey`, `uint_le`, `varint`, `uint_string`,
`uint_text`, `int`, `json`, `json_any`, `typed_record`, `https_url`,
`p2pkh_address`, `wallet_protocol`, or `certificate`. `leading_zeros`
is required as `allow` or `refuse` only for `uint_string` and `uint_text`.
`normalize` for `utf8` is `none`, `ascii_lower`, `unicode_upper`, or
`unicode_lower`. A default is allowed only for an optional capture and is one
`hex`, `str`, `num`, or `json` literal.

`from` selects exactly one source: `field` (a -64 through 63 field index),
`slot`, `locking_key:true`, `satoshis:true`, `script:true`,
`admit_index:true`, `literal`, or an earlier `capture`. A source may then
select exactly one modifier: `range:[start,end]`, `json_path` (1–8 string
keys or non-negative indexes), `nested_template`, or `delimited`.
`delimited` has required lowercase non-empty `start_hex`, `end_hex`,
`max_scan` (1–65,536), and `search` of `bytes` or `hex_text`. A
`typed_record` additionally requires 1–16 ordered `fields`, each with
`name` and a `type` of `string`, `int64`, `number`, or `raw`.

`checks` is an array. Every check has `op`; its other members are fixed by
the operation: `eq` (`a` and one of `b`, `hex`, `str`, `num`), `in`
(`a`, `values`), `range` or `len` (`a`, `min` and/or `max`),
`present` or `exactly_one_present` (`of`), `hash160_eq` (`a`, `b`),
`brc42_signature` (`protocol`, `key_id`, `counterparty`, `data`,
`signature`, and `derived_key_equals_locking_key`), `brc52_certificate`
(`a` certificate capture), or `ascii_shape`
(`a` and either `class` with `len_min`/`len_max`, or `segments`).
`admit` is `{"output":"self"}` or
`{"output":"offset","offset":-8..-1|1..8,...}`. The offset form has exactly
one target condition: `target_not_op_return` or `target_spendable`.

`lookup` has required `record`, `indexes`, `selectors`, `combine`,
`require_selector`, `exclusive`, `order`, and `legacy`.

| Member | Type and accepted values | Required / default |
|---|---|---|
| `record` | capture-name array | required; at most 16 |
| `indexes` | objects with `name`, `capture`, `mode` (`exact`, `lower`, `multi`), optional `normalize` | required; at most 8 |
| `selectors` | objects with `field`, `type`, and either `index`, or `outpoint:true` with `outpoint_forms` (`underscore`, `dot`); optional `match`, `multi`, `multi_mode_field`, `first_group`, `presence`, `trim`, `normalize` | required; at most 12. Defaults: `match:exact`, `presence:present`, `trim:none`, `normalize:none`. |
| `combine` / `require_selector` | `first` or `and` / boolean | both required |
| `unknown_fields` / `ignored_fields` | `refuse` or `ignore` / typed field list | optional; `refuse` / empty (at most 8) |
| `list_all` | `field`, `value`, optional `mode` (`bypass` or `ignore`) | optional |
| `exclusive` | arrays of selector fields | required; at most 8 groups of 8 |
| `order` / `order_field` | `mode` (`primary_key`, `admitted_desc`, `admitted_asc`, `index`), optional `index` and `tie`; mapping field/values to modes | `order` required; `tie` defaults to `outpoint_display` when needed. |
| `paging` | `limit_field`, `offset_field`, `default`, `max`, optional `coerce` (`refuse`, `clamp`) | optional; `coerce` defaults to `refuse`; maximum is 1,000. |
| `hide_expired` | numeric `capture` and `unit:"unix_seconds"` | optional |
| `legacy` | `metadata:"omit"`, or `metadata:"fields"` and optional ordered fields | required. A field has `name` and exactly one `capture`, literal, or `runtime` (`outpoint` or `admission_time`), plus optional `omit_if_absent`. |

## Limits and budgets

All limits in this table are fixed.

| Area | Cap |
|---|---|
| Loader | 64 declaration files; 129 retained directory names; 4,096 directory entries scanned. |
| Declaration JSON | 64 KiB file; depth 12; 16 KiB documentation; metadata string 256 bytes; metadata URL 2,048 bytes. |
| Rules and captures | 8 rules; 32 captures per rule and 64 total; 16 checks per rule and 32 total; 4 declaration crypto checks; 8 JSON-decoding captures; 8 JSON-path segments and 128 total path steps. |
| Script grammar | 64 fields; 64 template parts across all outer and nested templates; 8 KiB literal bytes; 64 KiB per part; 256 KiB variable bytes; nested-template chain depth 2; 16 typed-record fields. |
| Capture grammar | Field indexes -64 through 63; JSON capture literal 16 KiB and depth 8; JSON key and legacy-field name 64 bytes; each delimiter marker 64 bytes; delimiter scan 64 KiB. |
| Checks and lookup grammar | 64 `in` values; 4 `ascii_shape` segments; 16 record captures; 8 indexes; 12 selectors; 8 ignored fields; 8 exclusive groups with 8 fields each; 32 legacy fields; paging maximum 1,000. |
| Index and selector values | 64 multi-index elements per output; 256 index entries per output; 64 multi-selector values per array and 256 per query; 16 KiB one selector value; 64 KiB canonical value key. |
| Admission runtime | 4 MiB locking script; 64 cryptographic checks per transaction and topic. |
| Lookup runtime | 16 KiB query JSON; 100,000 distinct candidate records. The next candidate returns `query_too_broad`. |
| Lookup answer | 10,000 outputs and 2 MiB BEEF per answer. A node applies a 2 MiB decode budget to the JSON answer of another host, which caps the elements of a freeform `result` array: about 14,400 bare zeros or 12,800 short strings. Output-list answers are unaffected. |
| Refusal path | 256 bytes. |

Configuration is separate from fixed caps.

| Setting | Default and bounds | Effect |
|---|---|---|
| `overlay.topic_max_bytes` | 256 MiB; 16 MiB through 1 TiB | Per-topic quota for the declared index and, separately, for stored-output bytes; restart-only. The stored-bytes side counts each transaction's BEEF once per topic plus an allowance for every stored output's record and index entries (780 bytes plus 6 per byte of the topic name), so a transaction with many small outputs counts what it writes. Before v3.10.2, the stored-bytes quota counted only BEEF. Outputs from those releases keep that stored-bytes charge after upgrade. At or over either, new admissions to the topic are refused and nothing is deleted. Concurrent submits can each overshoot by one transaction. |

## Index currency and recovery

A declared lookup namespace gains current coverage when a migration seed or
an index rebuild accounts for all applicable stored outputs.
Each canonical submit, GASP graph commit, or advertisement sync is one attempt
with its own token. Before that attempt can
store an admitted output or apply a declared removal, the node persists a
pending namespace/outpoint intent with the attempt token. A completed index
mutation retires only the intent with the matching transition kind,
transaction, and attempt token.
If the attempt returns after an error or recovered panic, the node reconciles
only that attempt against overlay storage. It marks the namespace dirty before
retiring an intent whose storage change landed; it retires an unapplied intent
without marking the namespace. Concurrent attempts for the same transaction,
and a different transaction pending at the same outpoint, preserve separately
owned intents. If an attempt returns with an index change unfinished, the
namespace is marked for reindex before that attempt's record is deleted.

At startup the daemon rebuilds indexes with unknown coverage from stored
outputs before serving overlay traffic. This includes missing or outdated
completion markers, interrupted rebuilds, restored declaration fingerprints,
and completion markers invalidated by a change to a retired v3.8 lookup prefix.
An incomplete rebuild reports `reindex_suggested` and is retried at the next
start.

A dirty index with a current coverage marker reports `reindex_suggested`.
The warning appears in `GET /admin/topics`, `/status`, and doctor output.
Serving and admission continue while it is present. For a dirty current-version
index, stop the daemon and run `anvil topic reindex MANAGER` to rebuild it,
clear dirty state and pending intents, and write the completion marker together.

If the process stops after an attempt writes its intent, the record remains
durable. Startup marks the namespace dirty even when the stop happened before
overlay storage changed. Ordinary returned errors and recovered panics reconcile
each attempt-owned intent before returning.

## Restart, stored data, and drift

Declarations are a boot snapshot. Adding, changing, or removing a file does
not alter the running manager; `GET /admin/topics` reports
`restart_required:true` until the node restarts. Removing a declaration stops
hosting and advertisement after restart, but keeps its stored outputs. Use
`sudo anvil topic prune MANAGER` while the daemon is stopped to delete the
topic's data; if prune is interrupted, run it again before adding that topic.

Each accepted file has a lowercase SHA-256 fingerprint of its exact bytes.
Adding or changing `mode` changes that fingerprint. At the next boot the
node rebuilds the new index generation from stored outputs before serving
overlay traffic. If the rebuild cannot cover all applicable outputs, the node
reports `reindex_suggested` and retries at the next start.
Version 3.10.x refuses a declaration containing `mode` as an unknown member
and names outside its grammar with `bad_name`. Wait until all nodes hosting
the topic run v3.11.0 before adding `mode` or using the expanded name grammar.
Remove `mode` before downgrading.

Operators can compare it with `sudo anvil topic list --json` or `GET /admin/topics`
before an application relies on a rule. Editing a declaration in place can make
nodes with the same manager apply different admission and lookup rules. Give a
changed declaration new, versioned manager and service names instead; run both
during a migration.

The three admission additions in v3.9.7 are strict grammar members. Hosts older
than v3.9.7 refuse to load a declaration that carries `single_match`,
`admit_on`, or `max_tx_beef_bytes`. A declaration without them behaves as it did
before. Adding any of them changes the file bytes and therefore changes the
declaration fingerprint.

