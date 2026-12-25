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

An unknown key under `[net]` in the base file is an error. `HTTPS_PROXY`, `HTTP_PROXY` and
`NO_PROXY` are ignored in every mode, including `off`. `net.proxy` is the only
outbound proxy setting.

### A settings overlay that is ignored as invalid

When `settings.toml` in the data directory is ignored because of some bad key,
its `[net]` section is still read, on its own, but it never loosens the base
file's. The modes rank `off`, then `onion`, then `all`.

- The overlay's `[net]` applies only if its mode is at least as strict as the
  base's. At the same strictness the overlay's values win, as the newer. At a
  lower strictness the base's `[net]` is kept whole, with a warning that says
  so.
- An unknown key inside the overlay's `[net]` is skipped on its own; the valid
  keys stay.
- A `proxy` value alone asks for no proxying: a proxy is never used under
  mode `off`, so with the base off, a bare `proxy` (even an unusable one) keeps
  the base, which is direct.
- If the overlay asks for more proxying than the base has (mode `onion` or
  `all`) but what it asks for cannot be used (the proxy is not
  `socks5h://host:port`, the mode is not `off`, `onion` or `all`, or mode `all`
  has no proxy), the node does not fall back to direct. It runs the mode asked
  for with no usable proxy: every connection that needs the proxy is refused
  with the fixed proxy error, and none is dialed direct. The node still starts.
  `anvil doctor` reports `net.proxy_mode` as a warning, and the load warning
  says that the settings cannot be used, without printing the proxy. Fix or
  remove the `[net]` section in `settings.toml` and restart.
- When the base is already at least as strict as what the overlay asks for, the
  base's `[net]` is kept.
- At the same strictness (`onion` or `all`) with a different proxy, the
  overlay's proxy replaces the base's, and the load warning says the proxy
  changed (it does not print either URL).

Keep `net.*` in the base file if you do not want an overlay to change it.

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

- **Trusted:** endpoints you configured: the connections to your mesh peers
  and seeds, broadcasters, data providers, the update source and the
  certificate authority. Any address is allowed, so peers on your own network
  keep working. The update source is the hosted release source (the GitHub
  releases API): the node checks it once at start to log "update available",
  unless `upgrade.discovery = chain`, and `net.proxy` routes it. The overlay hosts the node calls (lookups, submit
  propagation, GASP) are Trusted only when you named them, and only at the exact origin you
  named: scheme, host and port, with the default port filled in (`http` 80,
  `https` 443). Naming `http://10.0.0.5:8080` in `overlay.slap_trackers` does
  not make another port of `10.0.0.5` Trusted, nor `https://10.0.0.5:8080`.
  The origins are those in `overlay.named_peers`, `overlay.ship_trackers` and
  `overlay.slap_trackers`, and the overlay URL that a peer you named announces
  as its SHIP host, at the announced scheme, host and port. A peer counts as
  named only by proof this node holds itself: its BRC-31 identity key is in
  `mesh.allowed_peers` or in a `mesh.classes` peer entry, or it is on a
  connection this node dialed to an endpoint you configured in `mesh.seeds`,
  `peers.seeds` or a `mesh.classes` peer URL, and the identity is the one
  BRC-31 proved on that connection. The mesh dials `mesh.seeds` and the
  `mesh.classes` peer URLs; it does not dial `peers.seeds`, so a peer listed
  only there is named only if a dial of that exact URL happens (a learned-peer
  dial, for example) and BRC-31 proves it. A dial of your own that ended as a
  duplicate counts too: when two nodes list each other in `mesh.seeds`, the
  connection that stays is the one the lower identity dialed, and each node
  still names the other from its own dial while that peer is connected. The
  release's default seed (the one the guided installer writes) never names a
  peer when written as the installer writes it or in a spelling that folds to
  it (case, `ws://` or `wss://`, its default port, a trailing dot, a query, a
  doubled slash). An IP address, another name for that host or another port is
  a seed you chose, and names its peer. The remedy is to write that node's
  identity key in `mesh.allowed_peers`; a non-empty `mesh.allowed_peers` closes
  the mesh as a side effect. A connection the peer opened to you never names it by endpoint, since
  the endpoint of such a connection is whatever the client sent. Prefer `wss://`
  seeds: a plaintext `ws://` seed proves only who answered on the path, so a
  party on that path can answer the dial with its own key and be named. The announced URL is read only from the advert in this node's
  own SHIP store, which the node's `tm_ship` admission checked (the advert's
  signature by its identity key, and that the locking key is the one derived
  for it); it is never taken from another node's `ls_ship` answer. The set is
  replaced at each discovery, so a peer you stop naming loses its URL at the
  next one, and a topic that leaves the sync configuration loses its URLs at
  the next run. Fenced: after a discovery error, or after a named seed
  disconnects, the earlier set stays until the next successful discovery (up to
  `overlay.gasp_sync_interval_secs`). Plain host or `host:port` entries name
  both the `http` and the `https` origin on that port.
- **Public:** destinations a user supplied or another node advertised: web push
  endpoints, owner relay destinations, storage pull sources, and every other
  overlay host the node learns from a tracker's answer or a peer's
  advertisement, including the overlay URL of a mesh peer you did not name. The
  node dials public addresses only (https only for overlay hosts),
  checks the address it resolved, and dials the address it checked. Errors
  name a class, never the destination. A redirect cannot lead back to a Trusted
  host: once any hop of a request was Public, every later hop is Public, even a
  hop to a host you named.

If a peer on your own network announces a LAN overlay URL and you do not want to
name the peer in the mesh, you can list its origin in `overlay.ship_trackers`
or `overlay.slap_trackers`: be aware that either list replaces the default
trackers, and that `overlay.named_peers` switches the node to closed mode.

## The caveat for `all` mode

In `all` mode names resolve at the proxy, not at the node. So Anvil cannot
check what a public destination's name points to. A name that points to a
loopback or LAN address is refused by the proxy's own policy (Tor's exit
policy does this), not by Anvil. The one check Anvil makes without resolving is
on the name itself: a single label (`nas`) or a name ending in `.local`,
`.localdomain`, `.internal`, `.home.arpa`, `.lan`, `.home`, `.intranet`,
`.corp` or `.private` can only be a local name, so a public destination with
one is refused before the proxy sees it. This holds for every public
destination, in every mode: web push endpoints, owner relay destinations
(`ERR_RELAY_DESTINATION_REFUSED`), storage pull sources (`ERR_PULL_SOURCE`) and
the addresses mesh peers exchange. Use Tor, or a proxy that refuses
private destinations. A proxy that forwards to private addresses would let a user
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
| `net.proxy_mode` | warns when `onion` has no proxy, a proxy is set while the mode is `off`, or an ignored settings overlay asked for a proxy that cannot be used |
| `net.proxy_answering` | warns when the proxy does not answer a SOCKS5 greeting |
| `net.onion_endpoints` | warns when a `.onion` endpoint is configured with no proxy to reach it |
| `net.local_endpoints` | in `all` mode, warns when a configured endpoint is a loopback or LAN address |
