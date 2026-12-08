# Oblivious HTTP gateway

Oblivious HTTP (RFC 9458) lets a client send a request to your node through a
relay, so your node never learns the client's network address and the relay
never reads the request. Your node is the gateway: it decrypts the request,
runs it, and encrypts the answer.

The node does not run a relay. A relay is a separate party that forwards the
encrypted bytes. The privacy comes from that separation. A client that posts
to the gateway directly shows its address like any other client.

For every key and default see [Settings](settings.md#v391-ohttp-gateway-keys).
For the routes see the [API reference](../API_REFERENCE.md#oblivious-http-gateway-v391).

## What it does

- `GET /.well-known/ohttp-gateway` returns the key configuration
  (`application/ohttp-keys`).
- `POST /.well-known/ohttp-gateway` takes `message/ohttp-req` and answers
  `message/ohttp-res`.
- The decrypted request runs through the node's normal routes, in process, with
  no client address. Address headers in the inner request are stripped. The
  inner request may target only this node, may not target the gateway itself,
  and may not stream or ask for server-sent events. The answer is buffered
  under `ohttp.max_response_bytes`.
- The gateway is on by default (`ohttp.enabled = true`). Set it to `false` and
  both methods answer 404 `ERR_OHTTP_DISABLED`.

## Limits you may want to change

An OHTTP relay appears to your node as one outer address, and the requests it
forwards carry no client address. The per-address limits therefore count all
of a relay's users together. They share one allowance, which is
`ohttp.shared_limit_factor` (default `10`) times one client's allowance. Raise
the factor if a relay serves many users.

| Key | Default | What it bounds |
|---|---|---|
| `ohttp.per_minute` | `600` | Node-wide OHTTP requests per minute |
| `ohttp.max_in_flight` | `64` | Inner handlers running at once, node-wide |
| `ohttp.max_request_bytes` | `10502144` | The outer encrypted body |
| `ohttp.max_response_bytes` | `1048576` | The buffered inner answer |
| `ohttp.shared_limit_factor` | `10` | The multiple of one client's allowance that all OHTTP traffic shares |
| `ohttp.key_grace_minutes` | `1440` | How long the previous key still decrypts after a rotation |

The outer body is read under the same memory admission as the node's other
public body routes. A busy node answers 503 `ERR_OHTTP_BUSY` with
`Retry-After`, and a body that arrives too slowly answers 408
`ERR_OHTTP_REQUEST_TIMEOUT`. Every code is listed in [Settings](settings.md#v391-ohttp-gateway-keys).

## Keys

The key lives in `<data_dir>/ohttp`, which is created with mode `0700`; the
key file is `0600`. You never read it.

```sh
sudo anvil ohttp status    # key IDs, and when the previous key's grace ends
sudo anvil ohttp rotate
```

A rotation makes a new key. The previous key keeps decrypting for
`ohttp.key_grace_minutes`, then the node erases it. A client with an old key
ID gets a 422 with the problem type
`https://iana.org/assignments/http-problem-types#ohttp-key` and fetches the key
configuration again. `sudo anvil ohttp status` and `GET /admin/ohttp` show key IDs
and the grace end, never key material.

If the key file cannot be read or decoded, `anvil doctor` fails
`ohttp.key_unreadable`.

## Replay

The gateway keeps no replay store. A paid request cannot be replayed, because
the normal payment checks refuse a reused payment. An unpaid request, such as
a queue send, can be delivered more than once if someone replays the encrypted
bytes. An application that cannot accept that should carry its own message ID.

## What it logs and counts

The node logs no client address, no target path and no body for OHTTP traffic,
whatever `log.client_addresses` says. The counters are operator-only and carry
no path or address: requests decapsulated, refused by class (content type,
size, rate, key, decryption, Binary HTTP, target, nesting, streaming, busy,
deadline), answers too large, and inner and response failures. They are listed
in [Counters](counters.md).
