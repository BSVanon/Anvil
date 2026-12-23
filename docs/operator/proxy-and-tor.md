# Outbound proxy and Tor

By default a node dials out directly. Every outbound connection the node
makes goes through one network layer, and you can send some or all of it
through a SOCKS5 proxy, such as Tor. This guide is about the node's outbound
traffic. To let people reach your API through an onion address, see
[Onion service](onion.md).

## Settings

```toml
[net]
proxy      = "socks5h://127.0.0.1:9050"   # a SOCKS5 proxy; names resolve at the proxy
proxy_mode = "off"                        # off | onion | all
```

| Key | Default | Applies | Notes |
|---|---|---|---|
| `net.proxy` | empty | restart | A `socks5h://host:port` URL. Nothing else is accepted: `socks5://` is refused because it resolves names on this host; a user name, password, path, query or fragment is refused. |
| `net.proxy_mode` | `off` | restart | `off`, `onion` or `all`. Anything else fails configuration validation. `all` needs `net.proxy`. |

An unknown key under `[net]` is an error. `HTTPS_PROXY`, `HTTP_PROXY` and
`NO_PROXY` are ignored in every mode, including `off`. `net.proxy` is the only
outbound proxy setting.

## The three modes

| Mode | What goes through the proxy |
|---|---|
| `off` | Nothing. A `.onion` host cannot be reached. |
| `onion` | Connections to `.onion` hosts only. Everything else dials directly. A `.onion` host with no proxy is refused. |
| `all` | Every outbound connection. Nothing falls back to a direct dial, so if the proxy is down every dial fails. |

Through the proxy the node passes the host name as given and never resolves it
locally.

## Trusted and public destinations

The node divides its destinations in two.

- **Trusted:** endpoints you configured: mesh peers and seeds, broadcasters,
  data providers, the update source and the certificate authority. Any
  address is allowed, so peers on your own network keep working.
- **Public:** destinations a user supplied: web push endpoints, owner relay
  destinations and storage pull sources. The node dials public addresses only,
  checks the address it resolved, and dials the address it checked. Errors
  name a class, never the destination.

## The caveat for `all` mode

In `all` mode names resolve at the proxy, not at the node. So Anvil cannot
check what a public destination's name points to. A name that points to a
loopback or LAN address is refused by the proxy's own policy (Tor's exit
policy does this), not by Anvil. Use Tor, or a proxy that refuses private
destinations. A proxy that forwards to private addresses would let a user
reach your internal network through a push endpoint, a relay destination or a
pull source.

In `all` mode, trusted loopback and LAN endpoints become unreachable too. A
peer on `192.168.x.x` or `127.0.0.1` that you configured cannot be dialed
through Tor. Run such a peer on a public address, or use `onion` mode.

## Setting up Tor

1. Install Tor and run it with its default SOCKS port, `127.0.0.1:9050`.
2. Set the proxy and the mode:

   ```sh
   sudo anvil config set net.proxy=socks5h://127.0.0.1:9050
   sudo anvil config set net.proxy_mode=onion
   ```

3. Restart the node and run `anvil doctor`.

Use `onion` when you only need to reach `.onion` peers. Use `all` when the
node must not reveal its own address to anyone it dials. Expect `all` to be
slower and to make clearnet peers that dislike Tor exits harder to reach.

## Commands that dial out

The CLI commands that dial out use the node's proxy mode. If the node's
settings or its unit cannot be read, the command stops and names the unit
instead of dialing directly. `anvil wallet` reaches the node's own `node.api_listen` address directly (a
wildcard or loopback host over loopback, a node bound to one private or
link-local address over that address) and is not proxied. It refuses a
listener the node's user did not run (see [Local credential
safety](admin-api.md#local-credential-safety-v3102)).

## Doctor rows

| Row | Meaning |
|---|---|
| `net.proxy_mode` | warns when `onion` has no proxy, or a proxy is set while the mode is `off` |
| `net.proxy_answering` | warns when the proxy does not answer a SOCKS5 greeting |
| `net.onion_endpoints` | warns when a `.onion` endpoint is configured with no proxy to reach it |
| `net.local_endpoints` | in `all` mode, warns when a configured endpoint is a loopback or LAN address |
