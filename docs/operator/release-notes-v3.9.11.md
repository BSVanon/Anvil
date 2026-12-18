# Anvil v3.9.11 release notes

This release lets a gateway run on its own public IP addresses, with no domain name: its API, `/mesh` and HTTPS answer on
up to four public IPv4 or IPv6 addresses, and it gets and renews Let's Encrypt certificates for those addresses by itself.
Nothing changes on a node that doesn't set the new keys. Nodes on v3.9.10 upgrade straight to v3.9.11.

## Read before you upgrade

- Upgrade with `sudo anvil upgrade`, one run per box, as always.
- **No behaviour change by default.** `gateway.api_ips` is empty and `gateway.ip_tls` is off unless you set them. Named
  gateways, standard nodes and existing configs load and run as before.
- **Let's Encrypt limits for IP certificates.** Let's Encrypt allows five certificates per seven days for the same IP. A
  gateway keeps its IP certificates in `<data_dir>/acme-ip` and reuses them across restarts and upgrades, so keep the
  data directory when you reinstall. Try a new setup against Let's Encrypt staging first
  (`gateway.ip_acme_directory = "https://acme-staging-v02.api.letsencrypt.org/directory"`).

## New

- **Gateways on their own IP addresses (`gateway.api_ips`).** A gateway can list up to four public IPv4 or IPv6
  addresses (write IPv6 without brackets). A request whose Host is one of them reaches the node's API, and `/mesh` is
  served on them over TLS when the client sends no server name. `gateway.api_host` becomes optional when `api_ips` is
  set. Private, shared (CGNAT), loopback, link-local, multicast and IPv4-mapped addresses are refused, as is a list of more
  than four. On a gateway with `api_ips`, an IP in `node.public_url` must be `https://`, must be listed in `api_ips`,
  and IPv6 goes in brackets; a gateway without `api_ips` loads an IP `public_url` exactly as before. A listed IP can't
  also appear in `api_host` or the sites file.
- **Installer: `ANVIL_API_IPS`.** Give a comma list of addresses, or `auto` to read the server's interfaces: public IPv4
  and stable public IPv6 are kept, temporary and deprecated IPv6 are dropped, and a NAT-only server stops with
  `no public address on this machine's interfaces (NAT?) — set ANVIL_API_IPS to the server's public IP(s)`. The guided
  install accepts `auto`, a list of IPs or a domain at the API host prompt.
- **Certificates for the gateway's IPs (`gateway.ip_tls = "acme"`).** With `gateway.acme_accept_tos = true` and port 80
  reachable on every listed IP, the gateway orders one certificate per IP over ACME HTTP-01 with its own ACME account,
  using the `shortlived` profile (about 160 hours) by default. It serves each certificate to clients that connect by IP,
  renews when half the lifetime is left, retries a failure after 10 minutes doubling up to 6 hours, and keeps serving the
  current certificate until it expires. New keys: `gateway.ip_tls`, `gateway.ip_acme_directory` (default Let's Encrypt
  production) and `gateway.ip_acme_profile`. Named hosts keep using autocert exactly as before.
  Changing `gateway.ip_acme_directory` (for example from staging to production) orders a new certificate for each IP at
  the next start, and the old one is served until the new one arrives. Every order is preceded by a saved retry time, so
  a crash or restart in the middle of an order can't start a burst of new orders; a certificate that was issued but
  could not be written is served from memory and its write is retried, with no new order.
- **Doctor: `gateway.api_ips` and `gateway.ip_cert`.** `gateway.api_ips` warns when a listed IP isn't on the server's
  interfaces and fails when it isn't public. `gateway.ip_cert` fails when the ACME terms aren't accepted or a certificate
  is missing, expired or not yet valid, and warns under 48 hours or after a failed renewal.
- **Content on IP hosts runs sandboxed.** HTTPS `/content/` responses on the gateway's IP hosts carry
  `Content-Security-Policy: sandbox allow-scripts allow-forms allow-popups allow-popups-to-escape-sandbox allow-downloads allow-modals`.
  Pages run with an opaque origin, so they can't share browser storage or cookies with other sites or with the API. An
  app that needs browser storage or cookies needs a name: a site domain or a label host.

## Fixed

- **Safer HTTP redirects.** The port-80 redirect to HTTPS now builds its target from the checked host plus the request's
  path and query only. An opaque request target, or a path that doesn't start with `/`, gets 400.

See [IP-only gateway](gateway.md#ip-only-gateway) for the setup, and [settings](settings.md) for the new keys.
