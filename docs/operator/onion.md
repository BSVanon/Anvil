# Operator Guide — Onion Service

This covers reaching a node's REST API (the `api_listen` port, 9333 by default — not
the mesh-peering port) through a Tor onion address: how to set one up, which routes work
once it's there, what still doesn't work over one, and what to keep an eye on. It assumes
you can run a Linux service and edit a config file, but have never touched Tor before.

## Setting up the onion service

The onion address itself is entirely Tor's job — Anvil has no idea a request arrived over
one, and nothing here needs an Anvil config change by itself. Install Tor first; the Tor
Project's own guide covers that for every platform:
<https://support.torproject.org/little-t-tor/getting-started/installing/>.

Once Tor is installed, two lines in its `torrc` point an onion address at the API:

```
HiddenServiceDir /var/lib/tor/anvil-api/
HiddenServicePort 80 127.0.0.1:9333
```

- `HiddenServiceDir` is a directory Tor manages — it generates and keeps the address's
  private key there. Create it empty and owned by the user Tor runs as; Tor fills it in.
- `HiddenServicePort` maps a virtual port (the one clients see in the address, `80` above
  — `443` is the other common choice, so a bare `http://` or `https://` address needs no
  port suffix) to where Tor should actually deliver the connection. `127.0.0.1:9333` is
  Anvil's default `[node] api_listen` — use whatever port your node is actually configured
  on if you've changed it.

Restart Tor to pick up the change (`sudo systemctl restart tor`), then read the new
address out of the `hostname` file Tor writes inside `HiddenServiceDir`. The Tor Project's
own setup guide has the full syntax, including unix-socket and client-authenticated
variants: <https://community.torproject.org/onion-services/setup/>.

That one `torrc` change already works against Anvil's default config. From there, pick
one of two layouts:

- **Keep the clearnet listener.** Leave `[node] api_listen` at its default
  (`0.0.0.0:9333`, or whatever it already is) and the onion address just sits on top of
  it. The API answers both ways — ordinary clearnet HTTP/HTTPS, and the onion address —
  at the same time, with nothing else to change.
- **Loopback only.** Set `api_listen = "127.0.0.1:9333"` in `anvil.toml` and don't open
  the API's port in your firewall. The onion address becomes the only way into the API
  from outside the box. This doesn't affect Anvil's own local tooling: `anvil doctor`
  and the upgrade health check always reach the API at `127.0.0.1` on its configured
  port, never the externally-bound address, and the CLI help's examples already use
  `localhost`, so none of them notice the change.

## Which routes work over the onion

A plain node — no `[gateway]` section turned on — doesn't look at the `Host` header at
all. Every route answers exactly the same no matter what hostname a client sends, so the
onion address works for the whole API with nothing further to configure.

A gateway node is different: it uses the request's `Host` header to decide between its
own API and one of the sites it hosts. An onion `Host` reaches the API only when it's
exactly the configured `api_host` (or a loopback name); any other onion `Host` falls to
the sites mechanism instead, which 404s it — a `.onion` name can never carry the DNS TXT
record a site needs to qualify. See [the gateway guide](gateway.md) for how `api_host`
itself is resolved, and what happens if it's left unset.

## Adverts

### MessageBox

A MessageBox advert (BRC-33) names the host where a given identity wants its mail
delivered. Admitting one only checks that its signature is valid — the host string
itself can be anything at all, an onion address included, `http://` or `https://`.

That's just admission, though. For a node to actually treat a host as its own — serving
`/sendMessage` and the rest locally for identities that advertised it — the host also has
to pass the same qualifying filter [the messaging privacy guide](messaging-privacy.md)
documents: `https://` only, no loopback or placeholder names. A plain `http://` onion
advert is stored and findable like any other, but it never counts as anyone's home. So an
onion address only works for MessageBox routing once it's the same kind of `https://`
onion address the SHIP/SLAP section below sets up — a raw `http://` listener isn't
enough. Your own home host(s) come from `[node] public_url` plus anything listed in
`[messaging] home_hosts`.

### SHIP/SLAP

SHIP/SLAP advertisements (BRC-88, federation and discovery) are stricter: they must be
`https://`, full stop. That isn't an Anvil-specific rule — it's canon on every front that
matters: BRC-101 (which documents `https:` as today's production baseline for SHIP/SLAP
URLs), the canonical Go discovery library Anvil admits them through unmodified, and the
TypeScript SDK's own lookup resolver and SHIP broadcaster, which refuse anything else. A
plain `http://` onion advert is refused the same way a plain `http://` clearnet one would
be — there's no local exception for onion addresses.

An `https://` onion advert is accepted once the onion actually serves a certificate a
client will trust. A self-signed certificate won't do — nothing in the stack special-cases
Tor, so an ordinary client just refuses it the same as it would refuse any other
untrusted certificate.

Let's Encrypt doesn't issue certificates for `.onion` names. A few certificate
authorities do: HARICA, for one, issues domain-validated certificates for v3 onion
addresses (check its current terms and price). Either way, something needs to hold
that certificate and present it over TLS — a reverse proxy such as Caddy or nginx, sitting
in front of the plain-HTTP API and forwarding requests to it, is the normal shape, and the
same one Anvil's own startup log already points you toward if you run the API with no TLS
configured.

## What doesn't work today

Anvil has no SOCKS support and can't dial an onion address itself — only inbound
connections benefit from the onion; nothing changes for outbound ones. So an onion
address can never be:

- a mesh seed (`[mesh] seeds`)
- a SHIP or GASP sync target
- a header fallback peer (`[bsv] header_fallback_peers`)
- a named peer in a closed network (`[overlay] named_peers`)

Node-to-node mesh links, and every other connection the node makes outbound on its own
behalf — BSV P2P nodes, ARC, the block-explorer providers headers and content fall back
to — all stay on the clearnet regardless. The onion only changes how a client reaches
this node's API; it has no effect on how this node reaches anything else.

## Operations

**Back up `HiddenServiceDir`.** The files in it are the onion address's private key —
lose them and that address is gone for good; a fresh `HiddenServiceDir` only ever gets you
a different one. This is Tor's data, not Anvil's, so back it up the same way you would
any other key material on the box.

**Rate limits.** Anvil's API rate limiter buckets requests by client IP
(`[api] rate_limit`, `trust_proxy`, `trust_proxy_hops`). A Tor hidden service hands every
connection to whatever's listening on the configured port as a plain local connection — it
never carries the real visitor's address to begin with. So however the reverse proxy in
front of the API is wired, every visitor arriving over the onion lands in the same
rate-limit bucket — the one for the local address Tor or the proxy connects from — instead
of getting a budget each. That's the existing behavior; nothing here is asking for it to
change.
