# Authentication and payment

Two distinct mechanisms gate write/query access, and they are not
interchangeable:

1. **Bearer token** — operator authentication, derived from WIF:
   `Authorization: Bearer <token>` (or `X-Anvil-Auth: <token>`). This is the
   only credential that identifies a caller as this node's operator.
2. **x402 payment** — a per-request toll, not authentication. Anyone can
   publish/query by paying the node's price. Paying never identifies the
   caller as the operator.

Only the operator's bearer token unlocks a `private` envelope (one marked
`"private": true`) or its metadata — on `GET /data`, on an SSE
subscription, and on every discovery/metadata endpoint. A verified
x402 payment never unlocks one, by itself.

Every published envelope is also signed by the app's BSV key. The signature
proves authorship, but it does not replace bearer auth or x402 payment for
data write endpoints. [Messagebox authentication](API_REFERENCE.md#messaging-endpoints-brc-33)
does not use x402.

Get your auth token:
```bash
sudo anvil token
```

## Node-wallet sends

The node wallet submits sends through the configured broadcaster list. A
bound network acceptance records the transaction as `unproven`. An ambiguous
answer records it as `sending`, keeps its inputs locked, and retries it every
5 minutes after a minimum age of 2 minutes. A conclusive refusal records it as
`failed` and releases its inputs.

`POST /wallet/send` waits for that answer: accepted returns HTTP 200 with
`"status":"accepted"`, ambiguous returns HTTP 200 with
`"status":"sending"`, and refused returns HTTP 422 with a bounded refusal
detail. HTTP 200 for `sending` is intentional: the wallet is still retrying,
so a client must not create a replacement payment. The lower-level
create-action and sign-action calls accept delayed broadcast by default and
return the toolbox send-with results so callers can distinguish `sending`
from `failed`.

## Replaying a paid result

`POST /upload` and `POST /renew` keep successful paid replies for
`storage.upload_window_minutes` (up to the reservation expiry) and one hour,
respectively. After a lost reply, send the same payment transaction and
scheme identifiers, method, path, exact body bytes and BRC-31 identity.
The node applies current storage admission before returning the stored
success and receipt without settling again. This applies to BRC-105,
BRC-121 and direct payments. The
existing payment checks apply to other routes and when no matching result
is available. Failed service attempts remain subject to the existing
no-refund policy.

If settlement was interrupted before the paid handler ran, retry the original
payment and request. Keep the same identity, method, path and payload. An
eligible recovery record permits one handler attempt once settlement is
confirmed. While the outcome remains pending, follow the scheme's retry
response and keep the same payment.

- BRC-105 uses the same transaction and derivation prefix and suffix. A
  recovery retry can proceed after the wallet accepts the kept payment.
- BRC-121 uses the original payment headers within their timestamp window.
  A 503 `PAYMENT_KEPT` calls for the same retry. A background sweep can
  later record an unclaimed payment without running its original request.
- Direct payments use the same transaction and the saved request binding.
  A 503 `ERR_PAYMENT_SUBMIT_UNCERTAIN` calls for the same retry. Recovery
  checks that the network accepted the original transaction.

A matching BRC-105 storage retry with the same raw query receives 409
`ERR_PAYMENT_OUTCOME_UNCERTAIN` with `Retry-After` while the original is tracked
and its reply window and derivation prefix are live. Keep the same payment and
retry after that interval. If the 4,096-entry tracker was full when the original
settled, or if its reply window or prefix has expired, the usual payment and
storage checks apply. A `/renew` retry can then receive 503 `ERR_STORAGE_BUSY`
with `Retry-After` while the original holds the advertisement lock.

A completed storage request with a retained result returns that result. If an
identical retry misses its first lookup and the original saves a result before
the retry reaches the used-prefix refusal, the node returns that stored success
without running the handler or charging again.

In-progress tracking is held in memory. If the node restarts after consuming
the BRC-105 prefix and before saving the result, the used prefix receives the
ordinary 400 `ERR_INVALID_DERIVATION_PREFIX` refusal. The node keeps the fee.
An already-used payment with no recoverable attempt or retained result
gets the payment method's ordinary used-payment refusal.

## Certificate-gated paid routes

With [`[certgate.payments] paths`](API_REFERENCE.md#certificate-gated-paid-routes-v3102)
set, a request on a gated paid route goes through BRC-31 authentication, then
certificate admission, then the payment challenge and settlement, then the
handler. Admission is decided before any payment step, so a refused caller is
never sent a `402` and never pays: `401 ERR_BRC31_REQUIRED` without a BRC-31
identity, `403 ERR_CERTIFICATE_REQUIRED` or `403 ERR_CERTIFICATE_REVOKED`, or
`503 ERR_CERTIFICATE_CHECK_UNAVAILABLE` with `Retry-After`. On a gated
`/broadcast` the unauthenticated answer is `401 ERR_BRC31_REQUIRED` at any
price, and the free tip update comes after the certificate step too. A request
that has settled is served even if the certificate is revoked while it runs.

Three existing rules keep their place around that order:

- **Stored results replay first.** On storage `/upload` and `/renew`, the
  stored result of an identical settled payment, whatever the method, is
  returned before the certificate step. Nothing is served or settled again.
- **A started attempt may finish.** A payment on a multipart-capable route
  the certificate step gates by path (storage `POST /upload` and
  `POST /renew`, `POST /broadcast`, `POST /data`, `/relay/q` and
  `POST /q/{id}`; a side-car is priced by its entry, so it takes no such
  exception) recorded while its payer was admitted,
  whose attempt did not complete, may complete after a revocation: that is
  the one attempt the payment bought. Only the retry the payment step itself
  would take qualifies (same request binding, unexpired recovery record,
  same authenticated payer, prefix used by the same transaction, and a
  priced request); any other request is refused. On `/relay/q` and
  `POST /q/{id}` this is new in v3.10.2 for header payments as well: v3.10.1
  refused such a retry after the revocation.
- **Existing gates keep their order.** The messaging sender policy on
  `/relay/q` and the app-token gate of a token-model topic on `/data` reads
  answer before the paid-route decision, as before. Both refuse before any
  payment step.

Setting `paths` makes the whole node certificate-only for BRC-31: the
handshake asks every BRC-31 client for the certificate set, and a BRC-31
client without a matching certificate can't use any BRC-31 route, priced or
not. It waits out `api.brc31_certificate_wait` (default `10s`) and gets
`408 CERTIFICATE_TIMEOUT`. Plain HTTP routes and x402 payment without BRC-31
are unaffected.

## Paying a request

A production node offers two payment paths for a priced request:

- **BRC-121** (`x-bsv-*` headers): any BRC-42 wallet pays the node's own
  price to a one-time key. This is how clients pay the node; see
  [Paying the node's price with BRC-121](#paying-the-nodes-price-with-brc-121).
- **`X-Bsv-Payment`** (direct, no challenge), unchanged: it pays app prices
  (passthrough envelopes, a split envelope's app share) and serves x402
  clients. Send an Extended Format
  (BRC-30) transaction, as hex or base64, that pays the payees. Each input
  must carry the output it spends, so a plain raw transaction is refused, and
  Atomic BEEF is not parsed. The node checks every input's signature against
  the output it carries before it broadcasts the payment, and verifies at
  most 10 inputs: a transaction with none, with more than 10, or with an
  input that carries no output or no unlocking script is refused with 402
  and code `ERR_DIRECT_PAYMENT_UNVERIFIABLE`. A header that holds no transaction the
  node parses, Atomic BEEF included, is refused with 402 and code
  `ERR_PAYMENT_MALFORMED`.

`X402-Proof` was removed in v3.7.0. An unpaid request receives a proof-free
direct offer with `ERR_PAYMENT_REQUIRED` and no challenge coin is minted. An
`X402-Proof` header is never verified and buys nothing — most requests that
carry it receive `ERR_PROOF_PAYMENT_UNAVAILABLE` with the same direct offer,
but not in every case: paired with a BRC-121 `x-bsv-*` header it gets the
mixed-methods refusal instead; on a node that would otherwise send the
BRC-121 offer, it still gets this direct offer rather than that one; and a
verified tip subscription update that also carries it is routed through this
same payment check instead of the free tip path. So a valid `X-Bsv-Payment`,
BRC-121 payment or tip credential that also carries `X402-Proof` is refused
rather than accepted: send one payment method per request. A few
now-inert `[api]` settings (`x402_proof_scheme`, `x402_mint_burst`,
`x402_mints_per_minute`, `nonce_pool_size`, `require_mempool`) still parse, so
an old `anvil.toml` keeps loading; the node logs a warning naming each one set
to a non-default value, and none of them changes anything.

The proof-free 402 body has this shape:

```json
{
  "amount_sats": 100,
  "payee_locking_script_hex": "76a9...88ac",
  "payees": [
    {"role":"infrastructure","locking_script_hex":"76a9...88ac","amount_sats":60},
    {"role":"content","locking_script_hex":"76a9...88ac","amount_sats":40}
  ],
  "accepts": ["X-Bsv-Payment"],
  "code": "ERR_PAYMENT_REQUIRED",
  "description": "..."
}
```

`amount_sats` is the total. A one-payee offer omits `payees` and makes
`payee_locking_script_hex` that payee's script; a multi-payee offer includes
the itemized list. `description` is omitted for the ordinary unpaid response.
An attempted `X402-Proof` returns the same fields with code
`ERR_PROOF_PAYMENT_UNAVAILABLE` and a description.

When a 402 offers BRC-121, no challenge coin is minted: BRC-121 never needs
one.

**Direct payments need a broadcaster.** `[arc] enabled = true` builds an
ordered broadcaster list. By default it tries GorillaPool ARC, BSV
Broadcaster, WhatsOnChain, Bitails, and BananaBlocks. Configure the complete
order with `[[arc.broadcasters]]` entries whose `kind` is `arc`,
`bsv-broadcaster`, `whatsonchain`, `bitails`, or `bananablocks`. ARC and BSV
Broadcaster use lifecycle status APIs: their success means the named
transaction reached `SEEN_ON_NETWORK` or `MINED`. WhatsOnChain maps its
documented `already in mempool`, `already in the mempool`, and
`txn-already-known` replies to `SEEN_ON_NETWORK`; Bitails likewise maps error
code `-27` when its txid is absent or matches the submitted transaction.
BananaBlocks uses its native `POST /api/v1/tx/broadcast` endpoint with
`{"rawtx":"hex"}` and accepts only a txid-bound `accepted:true`
`SEEN_ON_NETWORK` or `MINED` result. It is last in the default order because
anonymous and free callers are capped at 10 broadcasts per minute per IP, and
a quick burst can be refused sooner: in a live test the fifth back-to-back
submission got HTTP 429. A 429 is never counted as accepted and starts the
usual 60-second cooldown.
This is node/mempool admission, not a block confirmation; only a proof-checked
`MINED` answer is confirmation.

A direct-payment broadcast has a 20-second budget, including failover. A
transport failure, timeout, or response-read error puts that broadcaster on a
60-second cooldown; HTTP 429/5xx does too. An answer counts only when it names
the submitted txid; a
mismatched answer does not count and can advance the walk to the next
broadcaster. A matching `REJECTED` answer is conclusive and ends the walk rather than trying
later broadcasters. Configured API keys of four or more characters are
redacted from provider response text before it reaches errors or logs.

Broadcaster URLs must not contain credentials. Put a credential in `api_key`;
URLs with userinfo are refused when the configuration is loaded.

The node accepts a direct payment only when the broadcaster reports that the
network accepted it:
`SEEN_ON_NETWORK` or `MINED`. `REJECTED` is an outright refusal with 402 and
code `ERR_PAYMENT_NOT_ACCEPTED`. Every other ARC transaction status, including
`SEEN_IN_ORPHAN_MEMPOOL`, may still transition to acceptance and is answered
503 with `ERR_PAYMENT_SUBMIT_UNCERTAIN`, no new offer, and instructions to
retry the same transaction. A node
with no broadcaster client refuses every `X-Bsv-Payment` with 402 and code
`ERR_DIRECT_PAYMENT_UNAVAILABLE`. Such a node cannot take a payment from a
client.

Discovery does not filter its method list by ARC availability. With
`[arc] enabled = false`, `/.well-known/x402` still lists BRC-121 and
`X-Bsv-Payment`. A 402 also advertises `X-Bsv-Payment` even though submitting
it gets `ERR_DIRECT_PAYMENT_UNAVAILABLE`; BRC-121 offer headers are absent
because that path could not be started. `anvil doctor` warns for this
ARC-disabled configuration.

The ARC answer must name the submitted txid. A mismatched answer is ambiguous.
A `MINED` answer is final only
when its BRC-74 merkle path proves that txid against the node's own header at
the reported height, and its block hash names that header. A missing or
unverifiable proof is answered 503 without a new offer until the node can
verify it. A transport,
server or response failure after submission is ambiguous: ARC may already
have accepted the transaction. It answers 503 with
`ERR_PAYMENT_SUBMIT_UNCERTAIN`, no new payment offer, and tells the client to
retry the same transaction. The node keeps the uncertain direct payment's
request binding and payees. Only a retry of that same request can use that
recovery record; if acceptance is then established, it is served once.

**One transaction pays for one request.** The node remembers the txid of every
direct payment it accepts in a durable, fixed-record replay file under
`data_dir` (`direct-payment-replays/records`), up to 100,000 txids. It refuses
a reused transaction with 402 and code `ERR_PAYMENT_REPLAYED`. The description
is “direct payment rejected: payment transaction was already used: one
transaction pays for one request”. When the set is full, the node keeps every
record and refuses a new payment with 503 `ERR_PAYMENT_REPLAY_FULL` and no new
offer until an entry expires. It also
refuses with code `ERR_PAYMENT_TOO_OLD` a payment mined more than 144 blocks
below the node's header tip.

**A payment buys one attempt; node fees are not refunded.** The node marks a
payment used when it accepts it, before the paid request runs. If the request
then fails, or the node crashes or restarts, or the connection drops, the fee
is spent and is not refunded; present a new payment to try again. Retrying the
same transaction is answered `ERR_PAYMENT_REPLAYED`
(`ERR_BRC121_REPLAYED` for BRC-121), except in the recovery cases documented
below, where a same-request retry is served once (the uncertain direct payment
and the BRC-121 journal). Refusals made before acceptance say to retry the same
transaction rather than pay again.

Known limits of the direct-payment replay record: it is retained for at least
24 hours and until the node's known tip is 290 blocks past its acceptance tip,
or until it reaches the 14-day ceiling. The fixed-record file is bounded and
is rewritten regularly. The capacity rule does not make an accepted transaction
replayable to admit a new one. While the record cannot be written, new direct
payments are refused before broadcast with 503 `ERR_PAYMENT_REPLAY_FULL`,
`Retry-After: 60`, and the instruction to retry the same transaction later;
recovery is retried every minute. A damaged header is repaired while keeping
every intact record, but a txid whose record was destroyed can pay once more.
A record written by a newer release is never overwritten; direct payments stay
refused until a release that can read it runs. A payment that stays unmined
for more than 145 blocks after acceptance can pay once more once its record
is forgotten, which can be as soon as 290 blocks after acceptance.
BRC-121 is unchanged: its durable records are the node wallet and its journal.

Known limit of the fixed-address (legacy) payment record: its record is pruned 24
hours after its expiry unless the node had marked it accepted. A stop of the node
between the broadcaster's acceptance and that mark leaves it unmarked, so a coin
of that payment that is mined after the 24 hours is credited to the bond or
default pot instead of earnings. The sats stay in the node wallet; only the pot
is wrong.

Known limit: a direct payment is not bound to the request it pays for, so
it pays for whoever presents it first. Someone who sees a payer's
transaction, for example while the payer waits to retry it after
`ERR_PAYMENT_NOT_ACCEPTED`, can present it first, and the payer's retry then
gets `ERR_PAYMENT_REPLAYED`. In the same way, any unused transaction that
pays the node's payee script at least the price, unmined or mined at most
144 blocks deep, buys one request for whoever presents it.

**Payment broadcasts are bounded.** The node waits at most 20 seconds for the
ordered broadcaster walk to answer a direct payment, and no longer than the request itself lasts. A
broadcast cut off this way has an ambiguous result, so the same
transaction—not a new payment—must be retried. Direct payments take one of
the 16 process-wide slots before any header decoding or verification. One
more is answered 503 with code `ERR_DIRECT_PAYMENT_BUSY` and a
`Retry-After`, without being broadcast, and the same transaction can be sent
again.

A refused payment answers 402, except where this section names 503. When
the refusal has a stable code, the body is
`{"status":"error","code":"ERR_...","description":"...","error":"..."}`.

## Paying the node's price with BRC-121

BRC-121 (Simple 402 Payments) lets any BRC-42 wallet pay the node's own
price. It pays only the node: checking or spending a payment to a derived
key takes the recipient's private key, so the node cannot take one for an
app, and it holds no app's money. App prices, both shares of a split
envelope included, are paid with `X-Bsv-Payment`.

**When the node offers it.** A 402 carries `x-bsv-sats` (the node's price
for the route) and `x-bsv-server` (the node wallet's identity key) only when
all of these hold:

- the node runs its wallet and has an ARC client;
- the request is not token-gated;
- every payee of the challenge is the node itself, at the node's own payee
  script;
- the node's price for the route is above 0;
- that node payee is not a fallback for a disabled passthrough or split
  model; and
- the stored header tip is no older than `bsv.header_stale_after_secs`
  (30 minutes by default).

Both headers are exposed to browsers (`Access-Control-Expose-Headers`), and
the five request headers are allowed by CORS. A route the node does not
price never makes an offer, and there the `x-bsv-*` request headers are
ignored: nothing is checked, broadcast or recorded. A node without its
wallet or ARC makes no offer either, and ignores the headers.

The BRC-121 402 has an empty body: it mints no challenge coin. If BRC-121 is
unavailable, the response advertises `X-Bsv-Payment` with the required
amount and payees instead.

**The paid request** repeats the request with five headers: `x-bsv-beef`
(the payment as a canonical-base64 Atomic BEEF, BRC-95), `x-bsv-sender`
(the payer's identity key), `x-bsv-nonce` (the base64 derivation prefix), `x-bsv-time`
(Unix milliseconds, as a decimal string) and `x-bsv-vout` (the payment
output's index). A request that also carries `X-Bsv-Payment` or `X402-Proof`
is answered 400 with code `ERR_BRC121_MIXED_METHODS`: pay by one method.

**The checks, in order.** Nothing is broadcast or stored before check 5
shows that the payment is valid and pays this node.

1. All five headers, in the shapes and lengths the reference middleware
   checks: a compressed public key, canonical base64 for both the BEEF and a
   nonce of at most 512 characters, and unsigned integers for the time and the output index;
   `x-bsv-beef` within the 256 KiB payment header cap.
   `ERR_BRC121_MALFORMED`.
2. `x-bsv-time` within 30 seconds of the node's clock, either way.
   `ERR_BRC121_STALE`. Keep the node's clock synced (NTP): a clock that is
   off refuses honest payers.
3. An Atomic BEEF whose subject transaction is held in full, with no bytes
   following the BEEF. Only the
   subject and the ancestry its verification reads are kept, and unrelated
   entries are dropped. The payment may have at most 10 inputs, each backed
   by its source transaction. `ERR_BRC121_BAD_BEEF`. Output `x-bsv-vout`
   must exist and pay at least the price. `ERR_BRC121_UNDERPAID`.
4. The output is P2PKH to the key the node wallet derives for itself from
   the sender, the nonce and the time: BRC-29's protocol `3241645161d8`, key
   ID `<nonce> <base64(time)>`, invoice number
   `2-3241645161d8-<nonce> <base64(time)>`. `ERR_BRC121_WRONG_KEY`.
5. Every input's signature, checked against the output it spends, and the
   BEEF's merkle proofs, checked against the node's headers. A BEEF with no
   proof at all is refused, since the wallet could never record it.
   `ERR_BRC121_UNVERIFIABLE`.
6. The transaction has not paid before. The node checks its replay memory,
   then durably journals the payment, then checks the node wallet's own
   record, which survives restarts. A current journal entry records the
   request binding and price, so only the same request can recover it at that
   price; a different request gets `ERR_BRC121_REPLAYED`. The journal has a
   64-entry live cap per client, held under one-way client hashes rather than
   addresses.
7. ARC accepts it, under the same rules as a direct payment: unconfirmed
   ancestors are submitted in dependency order before the payment, under
   one 20-second bound and one of the 16 shared slots. The payment must reach
   `SEEN_ON_NETWORK` or `MINED` and pass the same depth bounds. A conclusive
   refusal gets `ERR_BRC121_NOT_ACCEPTED`.
8. The node wallet records it as a wallet payment, with fixed text that
   carries nothing from the request. A failure leaves the journal entry for
   the sweep.

A node wallet that cannot derive the key answers 500 with
`ERR_BRC121_WALLET_UNAVAILABLE`. A payment the journal holds but ARC or the
wallet has not conclusively handled answers 503 `PAYMENT_KEPT`; a journal
that is full, fails to write, or has reached the client's 64-entry cap
answers 503 `PAYMENT_UNRECORDED`. Both carry `Retry-After`, no BRC-121 offer,
and tell the caller not to pay again but to retry the same request.

One client, counted as the rate limiter counts it, may have 4 BRC-121
payments in validation and up to 32 waiting for a place. A fifth waits for
up to 15 seconds and proceeds when a place frees. A thirty-seventh gets 503
`ERR_BRC121_BUSY`, no offer, and is not journaled. The same 503, with no new
offer, is returned when the shared payment replay set is full. An ambiguous
network or wallet outcome remains 503 `PAYMENT_KEPT`, also with no new offer.

On an eligible route, a 402 refusal repeats the BRC-121 offer headers. This
includes malformed headers, a stale payment time, unsupported Atomic BEEF,
a missing or underpaid output, an output paying the wrong key, unverifiable
inputs or proofs, a replay, and a conclusive rejection. An ambiguous failure
answers 503 and tells the caller to retry the same request. BRC-121 specifies
402 for every failed validation.

**What it unlocks.** An accepted payment is node coverage of what its output
paid, and nothing else. It unlocks unmonetized and `free`-model envelopes.
It covers a split envelope's node share but never its app share, and a
request pays by one method, so a split envelope stays redacted for a
BRC-121 payer: it is unlocked by an `X-Bsv-Payment` that pays both shares.
A BRC-121 payment never covers a passthrough envelope, never unlocks a
token-model envelope, and never unlocks a `private` envelope. As on the other
paths, a price is paid per request. The node's answer carries an
`X402-Receipt`, as on the other paths.

**Unclaimed payments.** The payer's wallet broadcasts the payment before it
sends the request. After checks 1 to 5, the node therefore writes the payment
to its journal before contacting ARC. It deletes the entry only after the
wallet records the payment or ARC conclusively refuses it. ARC busy,
timeouts, unreachable or still-processing answers, non-final statuses,
depth failures, wallet-record reads and wallet-record writes all leave it
kept. The journal is under `data_dir` (`brc121-journal`), holds at most 4096
payments and keeps each for at most 7 days.

For an entry written by the previous release, which has no request binding or
price snapshot, recovery uses the current price. If the node wallet already
holds that payment, it is refused as replayed.

Every 2 minutes, each payment kept for at least a minute is sent to ARC
again:

- **Accepted or mined:** it is recorded in the wallet.
- **Refused outright:** it is dropped. ARC's documented final transaction
  status is `REJECTED`; documented transaction-validation HTTP responses
  461 to 466 and 471 to 474 are also conclusive.
- **Anything else:** it is kept for the next sweep.

`SEEN_IN_ORPHAN_MEMPOOL` and `DOUBLE_SPEND_ATTEMPTED` are non-final and stay
for another sweep. The sweep has one ARC slot reserved outside the 16 slots
used by requests.

A payment ARC refuses outright at request time is never kept. A request
whose payment was kept is not served: its payment is recorded later.
`anvil doctor` shows the journal's size and its oldest entry, and fails when
the journal is full. The operator's `/stats` view counts offers,
acceptances, refusals by code, kept, claimed and dropped payments.

**What the node wallet stores.** Spending a BRC-121 payment takes the
payer's identity key, so the wallet stores that key with the payment,
together with the nonce and the time. It stores no request path, address or
other request data.

**A refusal can still cost money.** The payer broadcasts before the node
answers. A malformed, stale, underpaid, wrong-key, unverifiable or replayed
request; a conclusive ARC refusal; a stale-header proof failure; the
thirty-seventh concurrent payment; or a journal that is full, unwritable or
over its per-client cap can therefore be refused even though the transaction
later pays the node. `PAYMENT_KEPT` is different: do not create a second
payment; retry that same request while the node finishes the kept payment.

Known divergences: payer inputs are limited to P2PKH; `x-bsv-beef` is capped
at 256 KiB; and the wallet's pre-check and its eventual merge result can
disagree. Like the reference middleware, the in-memory replay set fails
closed at capacity.

**Proxies must allow long header lines.** A typical payment, with one input
and a mined parent, is about 1.3 KB of base64 in `x-bsv-beef`. A payment
with several inputs, unconfirmed parents or large parents is many times
that. Nginx's default `large_client_header_buffers 4 8k` refuses a header
line over 8 KiB with 400. In the server block that proxies to the node,
allow headroom above the node's 256 KiB value cap for the header name, colon,
spaces, line ending and proxy bookkeeping:

```nginx
large_client_header_buffers 4 260k;
```

## BRC-105 authenticated payments

On a paid route, a BRC-104-authenticated request can use the canonical
BRC-105 exchange. The 402 response adds `X-BSV-Payment-Version`,
`X-BSV-Payment-Satoshis-Required`, and
`X-BSV-Payment-Derivation-Prefix`; a successful paid response adds
`X-BSV-Payment-Satoshis-Paid`. BRC-105 is offered only when the node is the
sole payee. Raw Extended Format values in `X-Bsv-Payment` retain the direct
payment path; a JSON object selects BRC-105 and is never retried as raw EF.

Anvil adds a durable single-use rule beyond the base BRC-105 text: every
issued derivation prefix has a 15-minute expiry, is recorded before it is
offered, and is durably consumed before the paid handler runs. The existing
transaction replay record is also completed first. Node fees buy one handler
attempt and are never refunded.

The node checks the Atomic BEEF's merkle proofs against its own headers before
it records anything: a payment that does not verify is refused with
`ERR_PAYMENT_FAILED`, nothing of it is kept, and the same payment may be
presented again once it verifies (for instance once the node has the block).
A payment the node's wallet refuses conclusively is forgotten and its prefix
is released. A payment whose insertion is left uncertain (503
`ERR_PAYMENT_OUTCOME_UNCERTAIN`, `Retry-After`) is kept by the node, which
retries it itself at each scan tick and at the next start; the payer may also
retry the same transaction, and a retry adds no second record.

A prefix journal that cannot be saved is handled so that nothing is lost twice.
If the release of a claim cannot be written (`ERR_PAYMENT_RECORDING`), the node
retries the write before its next journal write; if it stops first, the release
is lost, and after the restart the claim stays used until the prefix expires (15
minutes). The payer then presents a new payment against a new challenge. A
journal that is damaged at start (a changed checksum, or a final record cut
short) turns BRC-105 off with a warning: no challenge is issued and the wallet
is not asked to take a payment. A failed compaction of the journal is logged and
retried at the next sweep tick; it does not stop paid requests.

Deliberate divergence from the BRC-105 text: an invalid submitted payment is
answered 400, as the TypeScript reference middleware does, where the text says
402. A stock client that receives a 402 pays again automatically; with a 400 it
does not.

Stable BRC-105 refusal codes are `ERR_BRC105_UNAVAILABLE` when the durable or
wallet-backed path is off, `ERR_MALFORMED_PAYMENT` for an invalid JSON payment,
`ERR_INVALID_DERIVATION_PREFIX` for an unknown, expired, busy, or used prefix,
and `ERR_PAYMENT_FAILED` when the Atomic BEEF or wallet acceptance fails.
`ERR_PAYMENT_OUTCOME_UNCERTAIN` means the transaction is already being
checked or the matching paid storage request is still in progress (409),
or wallet insertion or recording still needs recovery (503).
`ERR_PAYMENT_REPLAYED` is 409 when the BRC-105 gate recognizes an already
accepted transaction. `ERR_PAYMENT_REPLAY_UNAVAILABLE` means durable
transaction replay admission is unavailable. `ERR_PAYMENT_RECORDING` means either that the claim
could not be durably recorded before the wallet call (the wallet was not called
and nothing was taken), or that the wallet refused the payment and its claim
release could not yet be durably written (retry later). It never means that the
wallet accepted. The relay additionally uses `ERR_RELAY_PAYMENT_UNAVAILABLE`
when its configured price and the payment gate cannot be made consistent.

<a id="large-brc-105-payments"></a>

## Large BRC-105 payments (multipart)

Every paid route with a request body accepts
[BRC-118 multipart payments](https://github.com/bitcoin-sv/BRCs/blob/master/payments/0118.md):
`POST /upload`, `POST /renew`, `POST /broadcast`, `POST /data`, `/relay/q`,
`POST /q/{id}` on a paid queue, and operator side-cars with a fixed price or
`pricing = "sidecar"` (authenticated `auth = "brc31"` entries; BRC-105 needs
the caller's identity). Their BRC-105 402 challenges include the CORS-exposed
response header `X-BSV-Payment-Transports: header, multipart`. The paid `GET`
reads keep header-only payment: `@bsv/sdk` 4.1.1 cannot carry a multipart
payment on `GET` or `HEAD`. The existing `X-BSV-Payment` header transport
keeps its 256 KiB cap on every route. Apart from the refusals before a
challenge described below (among them, no challenge on these routes while
the node cannot record a payment), header payments answer as they did before
multipart. That includes a header payment whose recovery record cannot be
saved when it arrives: 503 `ERR_PAYMENT_RECORDING`, with `Retry-After` only on
storage, `/broadcast` and `POST /data`, as before; a multipart payment gets
`Retry-After` on every route. That is checked against the previous build,
exchange by exchange, for `POST /upload`, `POST /renew`, `POST /broadcast`, `POST /data`,
`GET /status`, `GET /headers/tip`, `/relay/q`, `POST /q/{id}` and fixed- and
side-car-priced side-cars, not for every paid `GET` read; the one difference
is the transport advertisement on the routes this release opts in.

A payment form (a signed `multipart/form-data` body whose first part is
`x-bsv-payment`) is read under the 7,340,032-byte form cap with the guard's
BEEF parse weight reserved for its length, about 88 MiB of the body guard for
a full form, on every multipart-capable route: `/relay/q`, side-cars and paid
queues as well as `/broadcast`, `POST /data` and storage. So any signed
caller can hold that much while its form is read, where v3.10.1 read those
three routes under their own bounds. A body that is not a payment form keeps
the route's own limit: a side-car's `max_body_bytes` (up to 8 MiB), the
relay's request bound, and so on, as before. A side-car entry that takes no
BRC-105 payment (free, or with no BRC-105 rail) keeps its `max_body_bytes`
for every form, a payment form included, refusing a longer one with `413`
unread, as before; once a payment form's prefix matches, a declared length
over the form cap is refused with `413` before the guard reserves anything
for it.

A challenge stays header-only (no `X-BSV-Payment-Transports`) for a request
whose multipart retry would not be the request the node quoted. `@bsv/sdk`
4.1.1 sends a call with no body as the payment part alone, dropping its
Content-Type, and sends `{}` for a JSON call with no body on the header
transport but nothing in the form. So a challenge is header-only on
`POST /q/{id}` and on side-cars when the quoted body is exactly `{}` under a
JSON type (a literal `{}` message included), and on side-cars when the quoted
body is empty under a type (`POST /q/{id}` refuses an empty message before
any challenge). An empty untyped body is offered both transports on a
side-car: either form of it reads back as no type and no body. With a header-only challenge the SDK pays by header when
its payment fits 8 KiB, and otherwise refuses before it pays
(`ERR_PAYMENT_TRANSPORT`, the payment aborted). `/broadcast`, `POST /data`
and `/relay/q` refuse a `{}` body before any challenge, so it never reaches
this rule.

When payment JSON exceeds 8 KiB and multipart is advertised, send the
authenticated retry as `multipart/form-data`. Put the `x-bsv-payment` part
first with `Content-Type: application/json`, then put the original request
body in the `body` part with its own `Content-Type`. In each part send
`Content-Disposition` followed by `Content-Type`, using exactly that
capitalization, with CRLF line endings and the standard multipart delimiters.
The reference clients and ordinary browser and Go `mime/multipart` framing
use this header form. The authentication signature covers the whole wrapped
request, including the outer Content-Type and wire body, and is checked
before the node reads the form. The server then restores the original body
and its content type. On `/broadcast`, `POST /data`, `/relay/q`,
`POST /q/{id}` and side-cars the restored Content-Type is the media type
without parameters, which is what `@bsv/sdk` 4.1.1 sends for the same call on
the header transport, so both transports serve the same request. A side-car is
also forwarded no Content-Type for an empty `application/octet-stream` part,
the SDK's form of an untyped zero-byte body, as the header transport sends it.
The original route's payload limit still applies.
TypeScript `@bsv/sdk` 4.1.1 `AuthFetch` selects multipart automatically for
eligible large payments.

A payment's recovery record binds the method, path, raw query, the media
type and the SHA-256 of the restored body. A header record keeps the type as
sent. On `/broadcast`, `POST /data`, `/relay/q` and `POST /q/{id}` a
multipart record binds a neutral type instead: the media type without parameters, with
`application/octet-stream` read as no type. The reason is that `@bsv/sdk`
4.1.1 labels an untyped body part `application/octet-stream`, while its
header transport sends no Content-Type for the same call. This diverges from
BRC-118 §4.3, which says the part's type matches what the client would have
sent without wrapping. The SDK makes an untyped call only with a zero-byte
body (it refuses a nonempty body without a Content-Type), so with the stock
SDK the difference is a zero-byte body sent with no type by header and as an
empty `application/octet-stream` part by multipart. A nonempty untyped
request, which only another client sends, is bound the same way. The handler
sees the part's label; none of these routes reads it (`/broadcast` treats any
type other than `application/json` as raw BEEF, and `POST /data`, `/relay/q`
and `POST /q/{id}` ignore the type). On `POST /data` the price is the node's
own `/data` price: a topic's declared price applies only to `GET` and `HEAD`
reads.

A side-car payment binds the side-car request scope instead: what the
side-car is asked to do. That is the entry, the payer identity, the method,
escaped path and raw query, the request headers the side-car is forwarded
(Content-Type among them) and the SHA-256 of the body. The challenge's prefix
is bound to that scope in the entry's current generation and, for
`pricing = "sidecar"`, to the price the side-car named for it. The paid retry
is charged that bound price and is not quoted again: a side-car that quotes
another price, stops quoting or answers differently after the 402 changes
nothing about the charge, and its answer to the paid forward is the one
attempt the payment bought. A recovery retry is charged the price its record
holds. A retry whose scope is not the quoted one (another request, or an
operator edit of the entry between the challenge and the retry) is refused
with `402 ERR_PAYMENT_REQUIRED` before settlement, on both transports, as on
the header transport before. A multipart record names the same scope under
its version tag, so either transport recovers the other's attempt.

After `503 ERR_PAYMENT_OUTCOME_UNCERTAIN`, retry the same payment with the
same method, path, query and body bytes. Which transport and type recover
depends on the record:

- A multipart record recovers on either transport with the same media type.
  No type and `application/octet-stream` are interchangeable.
- A header record recovers by header only with the type exactly as first
  sent, and by multipart with the same media type. A multipart part labelled
  `application/octet-stream`, the SDK's label for an untyped body, also
  recovers a header record sent with no type or as
  `application/octet-stream`. A header record with no type, retried by header
  as `application/octet-stream`, is refused: that fallback needs multipart.
- Size limits the switch. A payment over the 256 KiB header cap can't move
  from multipart to the header transport, and a form over 7,340,032 bytes, or
  a payment part over 4,194,304 bytes, can't move from the header to
  multipart.

Two shapes never recover across transports: a JSON-typed request with no
body, which the SDK sends as `{}` on the header transport and as a
payment-only form on multipart, and a typed request with no body, whose form
drops the type. `/broadcast`, `POST /data` and `/relay/q` refuse `{}` before
any challenge (below), and every other route answers these shapes with a
header-only challenge (above), so no SDK payment for them arrives by
multipart. Outside storage a payment buys one attempt: once served, the same
payment is refused with `400 ERR_INVALID_DERIVATION_PREFIX`. Storage replays
its saved result instead.

Before issuing a payable BRC-105 challenge to a signed caller on
`/broadcast`, `POST /data` or `POST /q/{id}`, the node refuses a request the
route can never serve, with the route's own answer and no challenge (an
unsigned caller's x402, BRC-121 and direct offers are unchanged):

- on `/broadcast`, a body longer than the 10,485,760 bytes the route reads
  (`413`), a body that holds no BEEF (`400`, for example an empty body or the
  SDK's default `{}`), or a BEEF the validator refuses before any proof is
  checked: unparsable, over the transaction-structure limits, or not a relay
  format (`422`, the same body the paid request would get);
- on `POST /data`, a node without an envelope store (`503`), a body that is
  not an envelope (`400`), or an envelope that fails validation, is over the
  durable payload size, or is over the ephemeral TTL maximum (`422`);
- on `POST /q/{id}`, a message that is empty or not UTF-8 text
  (`400 ERR_INVALID_MESSAGE_BODY`), then a send with no quote ID
  (`X-Anvil-Quote` or `X-Bsv-Quote`), or one no quote could have (not 32 hex
  characters, or naming a toll above the coin supply)
  (`404 ERR_TOLL_QUOTE_INVALID`). An unknown, used or expired quote is still
  decided after settlement. Both are checked on either payment transport:
  since v3.10.2 a header-paid send gets them before any `402` too, where
  v3.10.1 offered first and refused after settlement.

`/relay/q` reads and validates its whole request (size, destination, inner
type, headers and body) before it spends a free relay or offers a payment, as
before, so it needs no separate check. Its owner and destination limits also
run before settlement, as before, on either payment transport: a paid
request can meet `429` (`ERR_RELAY_BUSY`, `ERR_RELAY_RATE_LIMITED` or
`ERR_RELAY_HOST_BUSY`, with `Retry-After`) before its payment is settled. The
payment is then not claimed: send the same request with the same payment
again after `Retry-After`, before the challenge's prefix expires (15
minutes), and it is settled and served once. `@bsv/sdk` 4.1.1 `AuthFetch`
does not resend a payment by itself.

A paid request that reaches these checks anyway still gets them, after
settlement, as before. The one exception is a `/broadcast` body over
10,485,760 bytes, which no payment pays for. A signed paid `/broadcast`, by
form or by header (BRC-105, direct, BRC-121 or channel payment alike), is
read under that limit with the guard's parse allowance, so a longer body is
refused with `413`, and one the node could never parse with `413` or `503`,
at the read, before any settlement; it is never served truncated. A record
of an uncertain v3.10.1 attempt whose `/broadcast` body was between
10,485,760 and 33,554,432 bytes is therefore refused with `413` on retry.
While `/broadcast` checks a BEEF before the challenge, it reserves the
guard's parse allowance for it; when the node is too busy to reserve it, the
answer is `503` with `Retry-After` and no challenge.

| Case | Answer |
| --- | --- |
| Malformed payment form, or a payment form accompanied by an `X-BSV-Payment` header | 400 `ERR_MALFORMED_PAYMENT` |
| Payment part exceeds 4,194,304 bytes | 431 `ERR_MALFORMED_PAYMENT` |
| Whole multipart body exceeds 7,340,032 bytes (on every multipart-capable route, `/broadcast` included), or the unwrapped body exceeds the route limit | 413 |
| Server is busy admitting request bodies | 503 with `Retry-After` |
| Server is busy with sessions waiting for certificates | 503 `ERR_AUTH_CAPACITY` with `Retry-After` |
| Request body read timed out | 408 |
| The node cannot record any payment: its payment recovery store is full, or its directory cannot be read, written and searched (read-only, or a file in its place), or its disk has no more free space than one header payment's record can take (512 KiB) or the free space cannot be read; storage also when its disk is near the storage free-space floor. No payment is quoted on these routes, for any request shape, a header-only one included. Side-cars answer as in the list below | 503 `ERR_PAYMENT_RECORDING` with `Retry-After` |
| The store can record a payment but its disk lacks the room for one record of the largest multipart payment (12 MiB) | `/broadcast` and `POST /data`: 503 `ERR_PAYMENT_RECORDING` with `Retry-After`, no challenge. `/relay/q`, `POST /q/{id}` and side-cars: the header-only offer v3.10.1 made (no `multipart` in `X-BSV-Payment-Transports`) |
| A signed payment form sent to a side-car route with no BRC-31 chain (an entry changed to `auth = "none"`), its first part named `x-bsv-payment` in any MIME form within its first 8 KiB (or `max_body_bytes` + 1 bytes when that is less and the entry does not stream uploads). Those bytes are read only when the forward reads the body, under the entry's own timeout and after its own checks (which may answer first); any other body reaches the side-car byte for byte, and a body that fails to arrive gets the forward's own answer. On an entry that streams uploads (`stream = "response"`) the node holds those first bytes before passing them on, so a client that sends less than 8 KiB and then waits for an answer (a full-duplex stream) waits until the entry's `stream_idle_secs`, and a refused payment form reaches the side-car as a request whose body ends at once. A payment form is never unwrapped or forwarded | 400 `ERR_MALFORMED_PAYMENT` |

When low disk leaves room for a header payment's record but not the largest
one, `/relay/q`, `POST /q/{id}` and side-cars offer header payment only, byte
for byte as v3.10.1 did in that state, and a header payment then settles.
BRC-118 §4.1 makes a client assume header only when `multipart` is not advertised, and `@bsv/sdk` 4.1.1
`AuthFetch` then aborts a payment over 8 KiB before sending it
(`ERR_PAYMENT_TRANSPORT`, "no broadcast was requested": its
`preparePaymentTransport` refuses, then `abortAction` releases the prepared
transaction), exactly as it did against v3.10.1. A side-car, when the node
cannot record a payment, answers by configuration:

- BRC-105 only (`auth = "brc31"`, `pricing = "sidecar"`, or a fixed price on a
  node with no direct or BRC-121 rail): the store full, read-only or a file in
  place of its directory, 503 `ERR_SIDECAR_PAYMENT_UNAVAILABLE` with no
  prefix; low disk, the header-only BRC-105 offer.
- A fixed price on a node that also takes direct payments (an ARC client) or
  BRC-121: the store full, read-only or a file in place of its directory, a
  `402` with the direct or BRC-121 offer alone and no BRC-105 headers; low
  disk, that `402` plus a header-only BRC-105 offer. (Direct: tested. BRC-121:
  code reading, `issueSidecarPaymentOffer`.)
- `auth = "none"`: no BRC-105 offer at all, unchanged.

Bug fix in v3.10.2: v3.10.1 checked only that the store had a free slot, so
a side-car on a node whose recovery directory was read-only, or a file,
issued a BRC-105 header challenge and then refused the paid request with 503
`ERR_PAYMENT_RECORDING` after the payer had sent the payment. A side-car now
answers that state as it answers a full store, above, before any challenge.

Bug fix in v3.10.3: v3.10.2 made the header-only offer on a disk with no free
space at all, and a header payment whose record then could not be written
answered 503 `ERR_PAYMENT_RECORDING` after the payer had sent it. A disk
whose free space is at or under 512 KiB (twice the largest header payment),
or whose free space cannot be read, now answers as a full store does, before
any challenge. Between that and 12 MiB the header-only offer above is
unchanged.

The node advertises multipart only when it can record the largest payment, because a
client such as `@bsv/sdk` 4.1.1 `AuthFetch` sends the payment transaction to
the network before it sends the paid request. Limits that apply after that
point:

- The payment's Atomic BEEF must fit the node's transaction-structure limits,
  shared with `/submit` and `/broadcast`: at most 10,000 transactions, and
  an unconfirmed chain of roughly 7,000 transactions or fewer. Wallets with
  ordinary unconfirmed chains are far inside these limits.
- If the node becomes busy between the quote and the paid request, or cannot
  write the payment's recovery record, it answers 503 with `Retry-After`.
  Retry the identical request with the same payment before the quote expires.
  This is inherent: the node checks that it can record the payment when it
  issues the challenge, and a store that fills, or a disk that runs out of
  room, between the challenge and the paid request can only be found then.

## What a payment or app token unlocks

Every envelope's payload is unlocked envelope by envelope, by that
envelope's own rules, on `GET /data` and on the SSE subscription alike. Where
the node charges for the route (`GET /data` or `GET /data/subscribe`), the
node's own price is one of those rules, decided for each envelope like an
app's:

- An unmonetized or `free`-model envelope is unlocked by a payment with one
  output that pays the node's own payee script at least the node's price for
  the route. A node that charges nothing there serves it unpaid.
- A split envelope needs both shares: one output that pays its own payee
  script at least its price, capped at the node's `max_app_price_sats`, and
  one that pays the node's script at least the node's price.
- A passthrough envelope needs only one output that pays its own payee script
  at least its capped price. Passthrough is the operator's choice to let that
  app's envelope take the node's price; it never extends to other envelopes on
  the topic.
- A token-model envelope is unlocked only by an `X-App-Token` validated on
  its exact topic and signed by the `auth_pubkey` that envelope names. A
  payment never unlocks one.

A BRC-121 payment (above) counts as a payment to the node's own script of
what its output paid. It never pays an app, so it never covers a
passthrough envelope or a split envelope's app share.

A price is paid per request, not per envelope: one output of at least a
price, to a payee, covers every envelope in the response that asks that
payee that price or less. One output of 100 sats to the node's script
unlocks every node-priced envelope in the response when the node's price is
100. The node never adds outputs together: two outputs of 60 to one payee do
not cover a price of 100.

Who sets the rule. A topic's rule is read from one record, its pinned
rule-setter: the signer of the first public envelope on the exact topic that
carried a rule (passthrough, split or token), with the rule that signer last
published. Only that signer can change it, and only with an envelope whose
timestamp is not older than the recorded one (a change back to free counts).
Envelopes from other signers, `private` envelopes and backdated envelopes
never change it, and a flood of newer envelopes from other keys cannot hide
it. The node refuses envelopes dated more than `envelopes.max_future_skew_secs`
ahead. Each envelope is still redacted by its own rule. An operator can set
or replace the signer with `topic_rule_signers` or `anvil topic-rule`; with
no pin the topic has no rule and the node's price applies.

Pins are stored on the node. A pin formed by a durable envelope is permanent
and lasts until an operator clears it, even after its envelopes are deleted. A
pin formed only by ephemeral envelopes expires when its envelope does. Each
later envelope from the pinned signer, received after the pin formed, moves the
expiry to its own expiry if that is later, whatever its signed timestamp (older
ones and timestamp 0 too), and never changes the rule. A durable envelope from
the signer makes the pin permanent. When a pin lapses the topic is unclaimed
and the next rule-bearing public envelope claims it. A rule update (the pinned
signer, timestamp not 0, not older than the recorded one) works from either
kind of envelope, under a learned or an operator pin; an older durable envelope
never rolls the rule back. While a pin is live, other signers' envelopes of
either kind change nothing. Expired pins are deleted by the periodic sweep.
Removing a `topic_rule_signers` entry leaves its operator pin until
`anvil topic-rule clear`. Use `set`, not `clear`, to hand a topic over.
`GET /topics/{topic}` shows the pinned signer and price.

Known limits:

- A pin lasts until its expiry. Only envelopes from the pinned signer,
  received after the pin formed, extend it.
- Pins survive restarts, but expiry follows the wall clock and runs while the
  node is down. A forward clock step lapses pins early.
- Every stored pin counts toward `max_durable_store_mb`, not only durable or
  operator pins. Expiring pins are still written when the durable store is
  full.
- At most 10,000 expiring pins are stored at once; a lapsed pin counts until
  the sweep deletes it. At the cap, a new ephemeral-only claim forms no pin,
  though its envelope is still stored, and a later durable rule envelope from
  anyone can then claim the topic. Existing, durable and operator pins are
  unaffected. The node logs a warning and an operator health check warns while
  the store is at the cap. To hold a topic for sure, post one durable rule
  envelope or have the operator set the signer.
- The first claimer is per node, in that node's receive order. The operator
  override fixes it.
- After an operator clear, a new rule-bearing public envelope (or an operator
  set) pins the topic. An exact replay of a durable envelope the node already
  stores is a duplicate and does not pin. Config-declared entries are
  re-applied at boot.
- If the node cannot read a topic's pin (a store fault), a paid read of that
  topic answers 503 `ERR_TOPIC_RULE_UNAVAILABLE` with `Retry-After`, never the
  node's own price or a free redacted answer. A pin that cannot be decoded
  answers the same 503 until an operator sets or clears the topic's pin.
- Other storage faults while the node ingests an envelope answer 503
  `ERR_STORE_UNAVAILABLE` with `Retry-After`; nothing was stored, so the
  sender can retry. Validation refusals stay 422.
- On the first v3.9.2 boot, topics claimed under v3.9.1 only by ephemeral
  envelopes stay unclaimed until their app posts again.
- A publisher that always signs timestamp 0 stays fixed at its first rule.
- Envelopes dated more than `envelopes.max_future_skew_secs` (default 600)
  ahead are refused.
- After a restart, catch-up runs newest-first, so on an unclaimed topic the
  first rule-bearing envelope ingested pins.

## Topics are exact

`GET /data?topic=X` returns only topic `X`; durable topics used to match
`X:*` too. The other reads that name a topic are exact in the same way:
`GET /topics/{topic}`, `GET /identity/{pubkey}` (topic `identity:<pubkey>`),
`/app/{name}` and `/explorer` (topic `anvil:catalog`) and `/mesh/nodes`
(topic `mesh:heartbeat`). The SSE subscription was always exact. Mesh peers
still subscribe to each other by topic prefix.

