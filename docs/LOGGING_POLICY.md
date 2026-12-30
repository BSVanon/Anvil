# Logging policy

A node logs what an operator needs to run it. It does not log who its clients are unless the operator asks.

## The setting

```toml
[log]
client_addresses = "off"   # off | prefix | full
```

| Value | A log line carries |
|---|---|
| `off` (default) | no client address; the field is left out |
| `prefix` | the network only: IPv4 /24 (`203.0.113.0/24`), IPv6 /48 (`2001:db8:1234::/48`) |
| `full` | the address as the node saw it |

The setting covers the connecting address of any client or inbound mesh peer and any address a proxy header names (`X-Forwarded-For`, `X-Real-IP`, `Forwarded`). It takes effect at start. An unparsable address is dropped under `prefix` rather than logged whole. An `X-Forwarded-For` list is truncated entry by entry.

Seed and mesh advertise URL diagnostics record an empty address in `off` mode, the IP network when available in `prefix` mode, and the host and optional port in `full` mode. They omit the scheme, user info, path, query and fragment in every mode.

Overlay lookup recovery uses the same address formatting in its `host` field.

New events in `<data_dir>/mesh/connections.jsonl` and the in-memory `recent_connections` status views follow the same policy. The `endpoint` field is omitted when the filtered address is empty. Existing journal lines are kept until rotation removes them.

## What each family logs

| Family | Logs | Never logs |
|---|---|---|
| Chain access, overlay, content, payment, auth, admin | route, status, reason, error class, counts, durations and public chain data allowed by the rules below | request bodies, tokens, keys; a client address unless the setting allows it |
| Route guards and abuse limits (refusals, per-client limits) | route, status, reason, how many refusals were suppressed; the client address only as the setting allows | anything beyond that |
| Mesh (node to node) | peer identity keys; mode-filtered addresses in seed and mesh advertise URL diagnostics and connection history | full dial URLs in these diagnostics and the journal; inbound socket addresses unless the setting allows them |
| Messaging, queue, feed, claim, push, relay, OHTTP | counts, sizes, durations, error classes | **a client address or a destination, whatever the setting says** |

Rate-limit and abuse code may hold an address in memory to count it. The rule is about what reaches a log.

## What the node never logs

Whatever the setting, the node does not write these to a log:

- a client address from a public-route log line, unless `log.client_addresses` allows it, and never from the messaging family;
- secrets: node and app tokens, capability secrets, feed secrets, wallet material, the monitor URLs (`monitor.ping_url`, `monitor.fail_url`) and the alert URL (`ops.alert_webhook_url`);
- a destination: a relay next hop, a mailbox target, an outbound proxy address a client chose;
- a push endpoint, or the key of a push subscription;
- private keys of any kind, including the OHTTP key;
- payer detail: who paid, from which address, or the content of a payment.

A node logs a refusal as a reason code, a count and a size.

## Repeated lines

`log.repeat_limit_per_minute` (default `20`) caps how many records with one message template the node writes each minute. The excess collapses into one suppression summary line, so a flood of refused requests cannot fill the disk or hide other lines. See [Settings](operator/settings.md).

## Messaging-family code

Code for messaging, queues, feeds, claims, push, relay and OHTTP does not log a client address or a destination (a device endpoint, a mailbox target, a relay next hop), even under `full`. The reason: an operator who could match addresses across a login and a queue send could link a person to their traffic. Anvil carries ciphertext and does not need the link.

The capability box store (`internal/capbox`) and the `queue_*` API files are in the queue family.

A new package or file in one of those families complies by:

- not importing `internal/logaddr` (the guard test fails if it does);
- not passing `RemoteAddr`, the proxy headers, a destination or a value derived from one to any log call, including a wrapper such as `warn`;
- logging a count, a size or a reason instead.

## Standard library and third-party loggers

Go's `net/http` writes client addresses into its own error log ("TLS handshake error from ADDR", "panic serving ADDR"), and autocert handshake failures reach the same place. Every `http.Server` the daemon builds sets `ErrorLog` to `logaddr.ErrorLog()`, which rewrites those segments through the setting (dropped under `off`) and then replaces every IPv4 and IPv6 literal anywhere in the text, on every line, because error texts embed both socket addresses (`read tcp A->B`): `<addr>` under `off`, the prefix under `prefix`. The node's own local address is scrubbed too. The guard test fails on any non-test `http.Server` literal, or `new(http.Server)`, without `ErrorLog: logaddr.ErrorLog()` (a nil or other logger is rejected). Third-party libraries the node links (the SDK, the overlay engine, the payment middleware) were searched for log calls that carry `RemoteAddr` or the proxy headers, and none were found in the versions in use. That check is a point-in-time search, not an enforced property: the guard cannot see inside a dependency.

## How it is enforced

All client-address logging goes through `internal/logaddr` (`Args` and `Value`). A guard test, `TestNoClientAddressReachesALogOutsideLogaddr`, scans the non-test Go code of the whole module. It fails when a value from `RemoteAddr`, `X-Forwarded-For`, `X-Real-IP`, `Forwarded`, or the `internal/clientkey` address helpers reaches a `log`, `log/slog` or logger-wrapper call without passing through `logaddr`. It also fails when messaging-family code imports `logaddr`. A fixture test plants offending lines and checks the guard rejects them.

Use fixed messages, reason codes, registered route patterns and error classes. At every level, including Debug, keep request paths, queries, forms, Referer values, decoded bodies and upstream response text out of log records. This includes transaction IDs and outpoints derived from requests. Gateway logs omit transaction IDs and outpoints from every source. The source guard scans non-test Go code under the default and `nobdk` tags, following assignments and calls it can resolve by type. The address setting applies only to addresses formatted by `logaddr`.

Declared-topic logs report refusal codes, rebuild status and quota use. For the affected declaration and its detailed status, use `anvil doctor`, `/admin/topics` or `sudo anvil topic list`.
