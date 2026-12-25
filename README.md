<p align="center">
  <img src="anvil-logo.svg" width="140" alt="Anvil" />
</p>

<h1 align="center">Anvil-Mesh</h1>

<p align="center">A communication mesh for BSV apps. Signed data, real-time delivery, micropayment gating.</p>

## What it does

- **Publish** — Signed data envelopes propagate across the mesh in real time via authenticated gossip
- **Subscribe** — Real-time push via SSE, for envelopes and BRC-33 messages alike
- **Message** — Point-to-point messaging between identities. Send to a specific pubkey, not just broadcast
- **Discover** — Browse topics, metadata, publisher identity, demand, and federation health. Machines and humans can understand the mesh
- **Federate** — Canonical BRC-88 SHIP/SLAP advertisements published automatically to global trackers (the go-sdk default SLAP trackers). Your node is discoverable to any BSV overlay client within ~30 minutes of boot. Includes canonical UMP + Identity topics for paymail identity resolution
- **Earn** — Non-custodial x402 micropayments per request. Payment signatures verified via script interpreter
- **Verify** — Syncs block headers, verifies BSV transactions via BEEF proofs for payment gating
- **Broadcast** — Submit BEEF transactions with validation + ARC forwarding; bearer token OR x402 payment accepted

## Install

```bash
curl -fsSL https://raw.githubusercontent.com/BSVanon/Anvil/v3.10.2/scripts/install.sh | sudo bash
```

The script is a small bootstrapper: it downloads the release binary and `checksums.txt`, verifies SHA-256, then starts `anvil deploy --guided`. **Fresh installs** get the guided tour — node type, identity backup, funding address, and header sync. **Existing installs** run the installed `sudo anvil upgrade`, whose signed-release verifier preserves the existing identity and configuration.

The install script is served from GitHub (not a VPS) and is immutable at tagged commits. See [RELEASING.md](RELEASING.md) for supply chain details.

After a fresh install:

```bash
sudo ufw allow 8333/tcp              # mesh peering
sudo ufw allow 9333/tcp              # REST API
sudo anvil info                       # your identity + funding address
sudo anvil token                      # your operator auth token
```

Send 1,000,000 sats to the address shown, wait for 1 confirmation, then:

```bash
sudo anvil wallet scan
```

`sudo anvil wallet` shows the funding address, the exact spendable balance (the change basket; app baskets are not counted), and the confirmed sats at the identity address (what peers see as this node's bond). That last figure is a chain lookup through the configured bond-check service, so the bare command is not purely local. `sudo anvil wallet outputs` counts the outputs and the transactions by status (add `--list` to list the outputs, with `--limit` and `--offset` to page them), and `sudo anvil wallet send <address> <sats>` sends after asking you to confirm (`--yes` skips the prompt). Each command calls the matching `/wallet/*` route on the running node with the operator token and never prints it; add `-json` for machine output.

Node-wallet sends go through the configured broadcaster list. An accepted send becomes `unproven`; an unclear answer remains `sending` and is retried every 5 minutes once it is at least 2 minutes old; a conclusive refusal becomes `failed` and releases its inputs. `POST /wallet/send` returns 200 with `"status":"accepted"` or `"status":"sending"`, and 422 when refused. The lower-level create-action and sign-action calls remain delayed by default.

Your node is live. Run `anvil help` for the full command reference.

### Unattended install

For a box with no terminal — cron, cloud-init, a provisioning tool — set
`ANVIL_UNATTENDED=1`. Every question the guided tour would otherwise ask
must be answered by its environment variable instead:

| Variable | Required | Meaning |
|---|---|---|
| `ANVIL_MODE` | always | `standard` or `gateway` |
| `ANVIL_API_HOST` | gateway only | the domain or IP this gateway is reached at |
| `ANVIL_SEED`, `ANVIL_NAME`, `ANVIL_GATEWAY_PEERS`, `ANVIL_ACME_ACCEPT_TOS`, `ANVIL_ACME_EMAIL` | no | same defaults as an interactive install |
| `ANVIL_SET` | no | newline-separated `section.key=value` settings, applied before the first config is written |
| `ANVIL_AUTO_UPDATE=1` | no | enables the existing signed automatic-update timer after a healthy deployment |

A missing required variable exits immediately, naming it — the script never
hangs waiting for a prompt that can't be answered, and never guesses. If no
terminal is available and `ANVIL_UNATTENDED` isn't set either, it also exits
immediately with a message pointing here instead of failing with a raw
error.

The identity-backup screen (`type SAVED to continue`) is skipped too, and the
private key is never printed — logs capture stdout. **Back up the identity
file from the path the run prints** (`/etc/anvil/node-a.env` by default)
before you consider the install finished.

Example — fully unattended standard node, no terminal, downloads the
pinned release and checks its SHA256 the same as any other install:

```bash
curl -fsSL https://raw.githubusercontent.com/BSVanon/Anvil/v3.10.2/scripts/install.sh \
  | sudo env ANVIL_UNATTENDED=1 ANVIL_MODE=standard bash
```

Gateway mode also skips the funding screen in both interactive and
unattended installs — a gateway never spends from the node wallet on its
own, so there's nothing to fund. See [the gateway guide](docs/operator/gateway.md#install).

`--set` may be repeated after the installer command, and `--auto-update` is
the command-line equivalent of `ANVIL_AUTO_UPDATE=1`. Both are passed through
to `anvil deploy --guided`.

## Upgrade

If you already have an Anvil node, the canonical upgrade path is:

```bash
sudo anvil upgrade
```

That handles download, SHA256 verification, atomic binary swap, in-process v2→v3 data migration if needed, and a post-upgrade `anvil doctor --yes` self-heal pass. Only services that were running before the upgrade are restarted. Each restarted service's configured `api_listen` must answer `GET /status` with HTTP 200 and the expected version within 5 minutes (large nodes can take more than a minute to open their stores); use a duration such as `--health-timeout=10m` to change that limit. A unit whose config cannot be read is reported as not checked: a manual upgrade still restarts it but reports the upgrade as partial, and an automatic update refuses to start. If a health check fails, Anvil restores the `.bak` binary, restarts the same services, checks that they report the previous version, and exits non-zero with the failed unit names. Automatic rollback is disabled after either the upgrade command or a restarted daemon begins a data migration, because the older binary may not understand migrated data. Daemons durably append migration starts to `migration-started.log` under `data_dir`; if that marker changes during restart, Anvil leaves the new binary installed, prints the new marker lines, and gives manual recovery guidance. If the marker cannot be read before restart, services are still started and checked, but a health failure requires manual recovery because a startup migration cannot be ruled out. Works on any version from v2.3.0 forward. For nodes running v2.2.x or earlier (where the old `anvil upgrade` predates the auto-doctor step), use the `curl … | sudo bash` install.sh one-liner above — it detects existing installs and runs the same flow.

### Signed releases

Current versions accept only canonical `vMAJOR.MINOR.PATCH` release tags (while `--version 3.7.1` is normalized to `v3.7.1`). They download the binary, `checksums.txt`, and `checksums.txt.sig` from one resolved tag. Before the installed binary is touched, Anvil verifies the signature over the tag and the exact checksum file with a trusted release key, then verifies the binary's SHA-256 against that signed file. `sudo anvil upgrade --check` reports whether the latest release has a trusted signature.

Release metadata has a 30-second request deadline and strict size limits: 1 MiB for the GitHub API response, 64 KiB for `checksums.txt`, and 4 KiB for its signature. Binary downloads are streamed to disk, limited to 256 MiB, given 30 minutes overall, and stopped after two minutes without body data.

Upgrades download into the system temporary directory (`TMPDIR`, usually
`/tmp`). A GitHub upgrade needs room for one binary, at most 256 MiB. An
on-chain upgrade keeps compressed and unpacked copies there, at most 512 MiB
total. If `/tmp` is small, use `sudo TMPDIR=/path/with/room anvil upgrade`;
`sudo` does not preserve your own `TMPDIR`.

A first installation cannot be checked by a copy of Anvil that is not installed yet. Likewise, the first upgrade from a version without signed-release support cannot perform this check; verify that transition through the same trusted channel used for the original install. Later upgrades enforce signatures by default.

An unsigned legacy release can be installed only when it is older than `v3.7.0` and its signature asset is absent. For example:

```bash
sudo anvil upgrade --version v3.6.2 --force --allow-unsigned
```

`--force` permits the downgrade. `--allow-unsigned` applies only to a pre-`v3.7.0` release with no signature; it never ignores an invalid signature, an unknown signer, a timeout, or a server error. The SHA-256 checksum is still required to match.

Anyone can download a release's two checksum files and verify them by hand with a known public key:

```bash
anvil release verify --tag vX.Y.Z checksums.txt checksums.txt.sig --key PUBHEX
```

### Automatic updates

Automatic updates are off by default and are enabled separately on each server. Enable them with `sudo anvil upgrade auto on`; use `--delay 24h` to change the default 24-hour release delay (the allowed range is zero through 720 hours). `sudo anvil upgrade auto off` disables future runs without interrupting one already in progress. `sudo anvil upgrade auto run` performs one check even when the timer is disabled, and `sudo anvil upgrade auto status` reports the current setting (it reads the node's owner-only data directory, so it needs root or the node user). Add `--json` for a stable machine-readable response. Deployers can pass `anvil deploy --auto-update` to enable the default schedule only after a successful, healthy deployment; it cannot be combined with `--skip-health`, and dry runs never enable it.

The fixed per-server timer delay needs systemd 247 or newer. Older systemd releases ignore `FixedRandomDelay=` with a warning; the hourly timer still runs, but its randomized delay may change after a manager restart.

Each run resolves GitHub's latest release again. It installs only a stable `vMAJOR.MINOR.PATCH` release in the running major version that is newer than the installed version, old enough for the configured delay, and signed by a trusted key compiled into Anvil. The signature is checked from the small checksum files before the binary is downloaded, and the normal signed upgrade, restart, health check, rollback, and doctor flow still runs. Major-version upgrades remain manual. Drafts, pre-releases, unsigned releases, malformed tags, downgrades, and equal versions are never installed automatically.

The delay lets the publisher withdraw a release before automatic installation: deleting it or marking it as a pre-release before the delay expires removes it from the latest stable path considered by the next run. Automatic runs do not remember a candidate tag between checks.

If a downloaded binary cannot run its help check, or if the old binary is cleanly restored after a failed health check, that release is put on this server's skip list while it remains latest. A newer latest release is considered normally. Failures before installation are retried with an hourly exponential backoff capped at 24 hours. Immediately before installation, Anvil durably records the release and previous version. An interruption or any other unresolved failure leaves a needs-attention state and stops later automatic attempts. Check the services with `anvil doctor`, correct the problem, then run `sudo anvil upgrade auto on` to clear the marker and resume.

JSON status contains `enabled`, `delay_seconds`, `current_version`, and `next_run`; `next_run` is an RFC3339 time or null. If the timer cannot be queried, `timer_error` explains why and both `enabled` and `next_run` are null. `last_run` contains `at`, `result`, `release`, `eligible_at`, and `message`. `last_installed` contains the release and installation time. `skipped_releases` contains up to the 20 newest release, reason, and time records. `needs_attention` contains its reason and time. `installing` is null normally, or contains `release`, `from`, and `started_at` after an interrupted installation. `state_error` is null or explains why the state file could not be read; timer information is still returned in that case. The last-run result is one of `up_to_date`, `waiting`, `held_major`, `skipped`, `backing_off`, `busy`, `installed`, `installed_with_warnings`, `failed`, or `needs_attention`.

### Releases on chain

Every signed release can also be retrieved by its on-chain manifest transaction ID. `anvil release verify-chain <manifest-txid>` downloads and verifies every release binary without installing anything; add `--out <dir>` to keep the verified binaries. `sudo anvil upgrade --from-chain <manifest-txid>` verifies and installs the binary for the current platform, while `--check` verifies it without installing.

The on-chain path applies the same compiled-in release-key signature check and signed SHA-256 checks as the GitHub path. Transactions are fetched through Anvil's default transaction sources, so an operator can upgrade by manifest txid when GitHub is unavailable.

`anvil release publish` makes each manifest discoverable by adding output 1,
a one-satoshi P2PKH marker to the release discovery address; output 0 remains
the zero-satoshi manifest data record. The default address is derived from the
first compiled release key. `--discovery-address ADDRESS` overrides it for one
publish. The printed fee plan names the address and includes both the marker
output's bytes and its one satoshi in the exact funding requirement.

With the default discovery setting, `anvil upgrade` uses the hosted signed
release first and scans confirmed marker history only when that source fails.
Both sources must pass the same compiled-key signature verification, and the
selected manifest transaction enters the same part and checksum verifier as
`--from-chain`.

## anvil-mesh SDK

```bash
npm install anvil-mesh
```

```typescript
import { AnvilClient } from 'anvil-mesh';

const anvil = new AnvilClient({ wif: 'your-WIF', nodeUrl: 'http://your-node:9333' });
await anvil.publish('oracle:rates:bsv', { USD: 14.35 });
const data = await anvil.query('oracle:rates:bsv');

// v0.4.0: federation discovery + health for multi-node failover
const { nodes } = await anvil.peers();
const health  = await anvil.health();
```

[SDK documentation](sdk/ts/README.md)

## Documentation

| Guide | What it covers |
|-------|---------------|
| [Building on Anvil](docs/BUILDING_ON_ANVIL.md) | The nine primitive families, "want X, use Y", what operators set, the privacy boundary |
| [Publish](docs/PUBLISH.md) | Data envelopes, signing, topics, mesh gossip |
| [Earn](docs/EARN.md) | Payment models, x402 flow, monetization |
| [Discover](docs/DISCOVER.md) | Topic discovery, metadata, identity, demand, AI agents |
| [Verify](docs/VERIFY.md) | Payment verification, header sync, BEEF proofs |
| [Add Your App](docs/ADD_YOUR_APP.md) | 5-minute path from app to live mesh publisher |
| [App Integration](docs/APP_INTEGRATION.md) | Step-by-step guide for connecting your app |
| [Mesh Peering](docs/MESH_PEERING.md) | Bonds, node names, overlay discovery, connection logging |
| [API Reference](docs/API_REFERENCE.md) | All endpoints, SSE, messaging, discovery, auth |
| [Admin API](docs/operator/admin-api.md) | Authenticated node administration, transaction-folder writes, and CLI parity |
| [Settings](docs/operator/settings.md) | Configuration layers, live operator keys, and v3.8.0 settings |
| [Install](docs/operator/install.md) | Install and configure a node service |
| [Payment Policy](docs/NON_CUSTODIAL_PAYMENT_POLICY.md) | Non-custodial design constraints |
| [Capabilities](docs/ANVIL_CAPABILITIES.md) | Machine-readable reference for AI agents |
| [Peer Classes](docs/operator/mesh-classes.md) | Receive-only peer classes: take in chosen topics, send nothing |
| [Onion Service](docs/operator/onion.md) | Serving the API over Tor: setup, adverts, limits |

## Live network

| | |
|---|---|
| Explorer | https://node.example.com |
| x402 discovery | https://node.example.com/.well-known/x402 |
| Topic discovery | https://node.example.com/topics |

## Requirements

- Linux (amd64 or arm64)
- 1 GB RAM minimum, 2 GB recommended for a busy node. Measured peak resident
  memory is about 110–260 MB per node, and about 390 MB on a node whose wallet
  holds a long repair history.
- 1 GB disk minimum. A typical node uses about 0.2–0.5 GB (headers ~80 MB plus
  data stores); allow 3 GB or more for a busy node, plus each declared topic's
  quota (`overlay.topic_max_bytes`, 256 MiB by default).
- Go 1.27.5 or later to build from source (an older Go 1.21+ downloads it
  automatically); the release binary has no runtime dependencies.
- No full blockchain download. Headers only (~80 bytes per block).

## License

See [LICENSE](LICENSE.txt).
