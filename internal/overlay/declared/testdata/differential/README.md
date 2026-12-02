# Golden differential vectors

Each file holds the vectors for one pair: a compiled overlay service and the declaration that replaces it.
The files are `offer.json`, `listing.json` and `vault.json`.
Their declared answers assume `member_match: "case_fold"`; new declarations default to exact member matching.

A case records two answers:
- `compiled`: the answer the compiled service gave;
- `declared`: the answer the declared service must give.

Test-only verifiers in the topics and lookups packages run the compiled code over every case. They fail when
the observed answer differs from `compiled`. A test in the declared package checks that the two columns agree,
except in bound cases.

## File

```json
{"schema": 1, "pair": "offer", "admission_fields": ["..."], "records": [], "cases": []}
```

- `pair` is the file's base name.
- `admission_fields` lists the members of the compiled admission metadata that admission answers project, in
  order.
- `records` are stored outputs that query cases seed. Each record has these members:
  - `id`;
  - `txid`: 64 lowercase hex characters in display order;
  - `vout`;
  - `admitted_at`: the admission time text stored with the record, or empty for a service that stamps its own;
  - `outputs`: the outputs of the record's transaction.

## Cases

| Member | Meaning |
| --- | --- |
| `id` | Unique within the file. |
| `kind` | `admission`, `query` or `compat`. |
| `note` | Optional explanation. |
| `compiled` | The observed compiled answer. |
| `declared` | The required declared answer. |
| `bound` | Present only when the two answers differ. It names the intended bound. |
| `unrunnable` | `{"reason":..., "where": "file:line"}` for a case the compiled code cannot be run on. No case uses it now. |

The input depends on the kind:
- **admission:** `outputs` lists the transaction outputs in vout order, each `{"script":..., "satoshis":n}`.
  An output's position is its array index. The transaction has no inputs.
- **query:** the store holds either the records named in `seed`, or `generate: {"from": id, "count": n}`.
  `query` is the exact service query body.
- **compat:** `script` is one locking script.

## Encodings

**Script bytes** are an array of segments:
- a string is lowercase hex;
- `{"repeat": hex, "count": n}` repeats that hex n times.

**Query text** is a string holding the exact body, or an array of segments:
- a string is literal text;
- `{"repeat": text, "count": n}` repeats that text n times;
- `{"hex": h}` gives the raw bytes h encodes, which need not be valid UTF-8.

**Long strings.** An answer string longer than 1024 bytes is written as
`{"sha256": lowercase hex of the SHA-256 of its bytes, "length": n}`.

## Answers

- **admission:** `{"admitted": [...], "fields": {"<vout>": {...}}}`.
  - `admitted` lists the admitted output positions in order.
  - `fields` projects each admitted output's admission metadata onto `admission_fields`. A member missing from
    the metadata is missing from the projection.
  - A case that admits nothing answers `{"admitted": []}`.
- **query:** one of these:
  - `{"records": [...]}`: record ids in answer order;
  - `{"count": n}`: the number of answered outputs, for a generated store;
  - `{"refused": true}`.
- **compat:** the exact compatibility metadata text as a JSON string, compared byte for byte, or `null` when the
  compiled parser gives no metadata.

Numbers compare by their spelling.

## Seeding

### Declared-side seeding

T4 owns full declared-side seeding. It writes the three migration declarations, runs declared admission over
every record's `outputs`, passes each admitted output and its unchanged `admitted_at` to the declared lookup
service, and runs the golden parity harness.

T2's capture-level harness calls `BuildCaptures` without interpreting a locking script. It covers only these
synthetic lookup-policy tests in `declared/lookup`: `TestQueryPrecedence`,
`TestOrderingTiesPagingAndExpiry`, `TestMemberRuleAndPagingPolicies`,
`TestUnicodeFoldAndMultiAnyAll`, `TestEveryOrderModeAndTie`,
`TestSparseIndexProbeAndCandidateCap`, and `TestCandidateBudgetCountsAcrossExactProbes`.

Every golden admission, query, and compatibility case in `offer.json`, `listing.json`, and `vault.json` remains
unexecuted on the declared side until T4. The capture-level tests claim no golden parity.

### Compiled-side seeding

**Records.** A query case seeds a fresh store through the compiled lookup service's backfill path. The metadata
is what compiled admission produced for the record's output. Where the stored entry carries its own outpoint and
admission-time text, those are replaced by the record's `<txid>_<vout>` and `admitted_at`. The offer service
stamps its own admission time.

**Generated stores.** A generated store backfills the record named by `from` once. It then writes `count` copies
of the stored bytes and holds no other record:
- each copy's txid is its index, 1 to `count`, as 64-digit hex, at output 0;
- in each copy, the outpoint member is updated and string members longer than 256 bytes are emptied. No query
  reads those members.

## Bounds

When the declared answer differs from the compiled answer, the case carries `bound`. Its value names one of the
intended bounds listed in the declared package documentation, under "Intended bounds". Every other case has
equal columns.
