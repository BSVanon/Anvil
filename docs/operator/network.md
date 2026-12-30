# BSV network: mainnet or testnet

A node runs on one BSV network, chosen by one key:

```toml
[bsv]
network = "mainnet"   # the default, and the value when the key is absent
# network = "testnet"
```

Only `mainnet` and `testnet` are accepted. Any other value (`regtest`, `main`,
`Testnet`, ...) is refused when the configuration loads, with the fixed message
`bsv.network must be "mainnet" or "testnet"`.

Set it at install, with the any-key install:

```bash
sudo anvil deploy --set bsv.network=testnet ...
```

It is a root-only key: it lives in the base file, never in the daemon-writable
settings overlay, and the admin API refuses to set it. The data dir records the
network at first start, so changing the key later does not move a node: the node
refuses to start on the other network's data. A new network needs a new data
dir.

With the key unset, a node is exactly the mainnet node it was: the same
defaults, the same generated configuration files, the same bytes on the wire
and on disk.

## What the key selects

One table (`internal/chainnet`) holds every value that differs between the
networks. The key selects:

| Value | mainnet | testnet |
|---|---|---|
| P2P message magic | `0xe8f3e1e3` | `0xf4f3e5f4` (testnet3) |
| Default P2P seeds (`bsv.nodes` fallbacks) | `seed.bitcoinsv.io:8333`, `seed.satoshisvision.network:8333` | `testnet-seed.bitcoinsv.io:18333` |
| Genesis block | `000000000019d668...8ce26f` | `000000000933ea01...7f4943` |
| Proof-of-work limit | `00000000ffff...ff` (compact `0x1d00ffff`) | the same |
| Checkpoint | block 976000 | the genesis block, plus 19 fixed blocks from go-chaincfg v1.7.1's testnet list (heights 546 to 1730000) |
| Difficulty algorithm (cw-144) from | parent height 504031 | parent height 1188697 |
| Minimum-difficulty blocks | no | yes: a block more than 1,200 seconds after its parent may claim the proof-of-work limit |
| Difficulty floor and difficulty check apply above | 976000 (the checkpoint) | 1188697 (the DAA height) |
| Script activation heights | go-sdk `MainNetActivationHeights` | go-sdk `TestNetActivationHeights` |
| P2PKH address version byte | `0x00` (addresses start with 1) | `0x6f` (addresses start with m or n) |
| Wallet network | `main` | `test` |
| Overlay network preset | mainnet | testnet |
| Chaintracks `network` (`/chaintracks/v2/network`, `/getChain`) | `main` | `test` |
| x402 discovery and manifest `network` | `bsv-mainnet` | `bsv-testnet` |
| Default `overlay.topics` | `anvil:mainnet` | `anvil:testnet` |
| Default SHIP/SLAP trackers | go-sdk `DEFAULT_SLAP_TRACKERS` | go-sdk `DEFAULT_TESTNET_SLAP_TRACKERS` |
| Default ARC (`arc.url`) | `https://arc.gorillapool.io` | `https://arc-test.taal.com` |
| Default WhatsOnChain base | `https://api.whatsonchain.com/v1/bsv/main` | `https://api.whatsonchain.com/v1/bsv/test` |
| Default Bitails base | `https://api.bitails.io` | `https://test-api.bitails.io` |
| Default BSV broadcaster | `https://broadcast.bsvblockchain.tech` | none (off) |
| Default BananaBlocks base | `https://bananablocks.com/api/v1` | none (off) |

Every address the node builds takes its network's form: invoice addresses
(`POST /wallet/invoice`), the funding address `anvil wallet` and `anvil info`
show, the addresses the wallet scan queries for the identity, invoices and
issued payment scripts, the legacy-scan row addresses, the addresses bond
checks query, payment and withdrawal scripts, and declared-topic
`p2pkh_address` captures. The one
exception is `anvil release publish`, which builds mainnet addresses on any
node, because signed releases are published on mainnet.

Every per-item key still overrides its value within the chosen network:
`bsv.nodes`, `arc.url`, `arc.broadcasters`, `providers.*_url`,
`overlay.topics`, `overlay.ship_trackers`, `overlay.slap_trackers`,
`mesh.seeds`, `bsv.header_fallback_peers`, `api.explorer_origin`,
`api.explorer_publisher` and `upgrade.discovery_address`.

## What is empty on testnet

The release defaults are mainnet's and are empty on testnet; the operator names
their own:

- the mesh seed (the guided installer leaves it out on testnet);
- the header-fallback peer (`bsv.header_fallback_peers` gets no default);
- the explorer origin and the explorer publisher;
- the secondary ARC URL (`arc.taal_url`);
- the release discovery address. With it empty, chain release discovery is
  off (`upgrade.discovery = "chain"` is refused; `hosted_then_chain` uses the
  hosted source only). Signed releases are published on mainnet.

A provider with no testnet endpoint named in its own documentation has an empty
testnet default and is off: the default broadcast walk leaves it out and the
provider list skips it. The `bsv.network` doctor row (`anvil doctor`,
`anvil doctor --report-json`, `GET /admin/doctor`) warns on testnet naming each
provider that is off, and is `ok` once every one has an operator-set base
(`providers.bananablocks_url`, or an `arc.broadcasters` entry for the
`bsv-broadcaster` kind). The row is absent on mainnet.

## What refuses to mix

- **Values of the other network, on testnet.** A testnet config that holds one
  of mainnet's own table values is refused at load with a fixed message: a
  default P2P seed in `bsv.nodes`, a default broadcaster or provider base (in
  `arc.url`, `arc.taal_url`, `arc.broadcasters` or `providers.*_url`), the
  mainnet default topic in `overlay.topics`, a mainnet release default (the mesh
  seed, the header-fallback peer, the explorer origin), or a release discovery
  address with the mainnet version byte. Testnet is new, so nothing that loaded
  before can break there.
- **Mainnet refuses nothing that loaded before.** The one exception is an
  invalid value of the new `[bsv] network` key itself (anything but `mainnet` or
  `testnet`), which is refused at load on purpose: a node meant for testnet must
  never start on mainnet because of a typo. A config with the key unset (or
  `mainnet`) loads exactly as it did before the key existed, with the same
  effective values, and the settings overlay is never dropped for it. A value that looks
  testnet-only, such as `overlay.topics = ["anvil:testnet"]` (a topic name is
  the app's own), a `.../v1/bsv/test` WhatsOnChain base, `test-api.bitails.io`,
  `arc-test.taal.com` or a testnet seed in `bsv.nodes`, loads and is used as
  written. The one check that always applied stays:
  `upgrade.discovery_address` must be a mainnet address.
- **The data dir.** A testnet node writes `network` (the text `testnet`) into
  its data dir at first start. A mainnet data dir has no such file: a node that
  never sets the key leaves its data dir unchanged. A mainnet node refuses a data
  dir that records testnet; a testnet node refuses a data dir that holds a
  header store or wallet but no record (a mainnet data dir). The header store
  also refuses to open when its genesis block is the other network's. That
  refusal logs `reason="header store holds another network's chain"`. For a
  data directory mismatch the daemon logs `error_class=network_mismatch` and
  points to `bsv.network` and `node.data_dir`. It exits before any store opens
  or any outbound call. The process that creates the testnet marker
  writes it with mode 0600. If that process runs as root, the `anvil` user
  cannot read the marker. An unreadable or empty marker stops startup with a
  `reason` that names the `network` file and tells you to make the whole data
  directory owned by the user the node runs as. For example, run
  `sudo chown -R anvil <data dir>`.
- **The mesh.** A testnet node puts `"network":"testnet"` in its interest frame,
  the first frame each side sends on a new connection; a mainnet node sends no
  network field, so its frames are unchanged, and a peer that sends none is
  mainnet. A peer whose frame names the other network (or an unknown one) is
  refused: the frame is not processed and every connection of that identity is
  closed. A testnet node processes nothing else from a peer until that peer's
  interest frame has passed, and sends no application frame until then
  (it sends only its own interest frame): its SHIP set, its private-home records and its catch-up requests
  are held until the peer's interest frame shows the same network, and any
  later application send to a peer whose network is not yet known is refused.
  A peer that sends no network field, or the other network, is never sent
  them, and a catch-up data request is never sent to a peer whose network is
  not yet known. A testnet peer that is admitted but does not send its interest
  frame within 60 seconds of the hold is closed (log reason
  `network_proof_timeout`) and its held sends are dropped. This is a fixed
  bound, not a config key. A mainnet node sends exactly as before and has no
  such deadline.
- **GASP and SHIP/SLAP.** A testnet node sends SHIP and catch-up frames only
  to a peer that has shown the testnet network, and receives them only from
  admitted mesh peers on it, and the default trackers and overlay preset are
  the node's own network's. An older mainnet node (before this release) has no
  gate of its own, so a testnet node never sends it SHIP records; a mainnet
  node on this release refuses a testnet peer at its interest frame. An
  operator-listed tracker or GASP peer on the other network serves outputs
  whose proofs do not verify against this node's headers.
- **Headers.** A header from the other network does not link to this
  network's genesis and fails the store's rules; on mainnet a testnet chain
  also fails the checkpoint.

## Testnet header rules, in brief

Testnet headers are checked from the testnet genesis block with the same
proof-of-work, linkage and most-work rules as mainnet. The difficulty floor
and the observe-only difficulty check apply above the DAA height (1188697),
where the cw-144 algorithm bounds a header's work; a header that falls under
the minimum-difficulty rule (more than 1,200 seconds after its parent) is
exempt from the floor, and the difficulty check expects the proof-of-work
limit for it. Below the DAA height testnet's history uses the 2016-block
retarget and the emergency adjustment, which the floor does not model, so only
proof of work, linkage and most work apply there.

The exemption is bounded by the node's clock: a minimum-difficulty header
keeps it only while its time is at most two hours past the node's clock, the
bound a BSV node puts on every block's time (Teranode v0.16.1,
`model/Block.go`, "more than two hours in the future"). A later one is held to
the floor like any other header. On testnet anyone can mine a
minimum-difficulty block by setting its time 20 minutes after its parent's,
and each such block moves the next one's earliest time 20 minutes on, so a
forger extending a synced store's tip runs at most about six such headers ahead
of the clock before the floor refuses the next. The honest chain overtakes
that with a few blocks, well inside the 144-block reorg limit. Mainnet has no
minimum-difficulty rule and its header rules do not read the clock. A node
whose clock is more than two hours slow refuses honest minimum-difficulty
blocks until its clock catches up, so keep the clock synced (NTP).

### Testnet checkpoints, and trust at first sync

A testnet store requires the 19 go-chaincfg v1.7.1 testnet checkpoint blocks
(`TestNetParams.Checkpoints`, heights 546, 100000, 200000, 300001, 400002,
500011, 600002, 700000, 800010, 900000, 1000007, 1100000, 1200000, 1300000,
1400000, 1500000, 1600000, 1700000 and 1730000) at their heights, and a reorg
may not take one off the chain. So a chain of minimum-difficulty-only headers
that forks from genesis is refused when it reaches height 546, and any other
chain that forks below a checkpoint is refused when it reaches that
checkpoint's height. Height 546 was checked against the recorded real testnet
headers; the 18 checkpoints above 546 rest on go-chaincfg v1.7.1 alone and have
not been checked against a second source.

`/status` and `anvil doctor` report the highest of these checkpoints at or
below the stored tip (the genesis block until the tip reaches 546), so a testnet
store that holds another block at one of them, for example one written with
`header_rules_enforce = false`, reports a checkpoint mismatch there. The store
keeps syncing and the remedy is a header rebuild (`anvil doctor`), as on
mainnet.

The limit: a fresh store (or one whose header store was rebuilt) trusts what
its first peer sends until it reaches the next checkpoint height. A lying P2P
or fallback peer can feed a forged chain that stops short of the next
checkpoint (at most 545 headers from genesis, and up to the gap to the next
checkpoint once block 546 is verified). A reorg is bounded to 144 headers, so
once such a chain is deeper than that, most work does not remove it, and the
store stays on it until it is rebuilt from a trusted peer. The difficulty floor
(above height 1188697) only compares a header with its predecessors, so it does
not stop a chain that is minimum-difficulty throughout.

Above the highest testnet checkpoint (1730000) there is no checkpoint at all.
There, the clock bound above covers a store that is synced: a lying header
source can add at most about six minimum-difficulty headers past its tip. It
does not cover what a store takes while it is behind. Each forged header may
be timed anywhere from 1,201 seconds after its parent up to two hours past the
clock, so a store whose tip is old can be fed one forged header per 20 minutes
between its tip's time and two hours past now: a store more than about 46
hours behind can be fed more than 144 of them, past the reorg limit. A fresh
store, or one rebuilt, takes a chain whose times are all in the past, so the
bound does nothing during a first sync. In those cases trust still rests on
the first peer within the difficulty floor, the minimum-difficulty spacing rule
and the 144-block reorg limit. To reduce that trust, start a testnet node's
first sync (and a sync after a long outage) from a peer you trust, and compare
the node's tip (`GET /chaintracks/v2/tip`) or a recent height with a source you
trust. Do not compare height 1730000: in enforce mode the store cannot
hold another block there, so that comparison proves nothing.

### Notes for operators

- **Header sync diagnostics.** A failed peer is identified by its one-based
  position in the effective `bsv.nodes` list. When `bsv.default_seeds = true`,
  the list removes duplicates and appends any missing default seeds. Use the
  peer order shown by `anvil doctor` or the effective config.
- **Upgrading boxes with both networks.** `sudo anvil upgrade` run as root
  loads each node's config in turn to find its release discovery source. The
  providers it builds for that (WhatsOnChain, Bitails, BananaBlocks) take their
  default base from the network of the config loaded last in the run; a
  `providers.*_url` the node's own config sets still wins. On a box that runs
  both a mainnet and a testnet node, a discovery request can therefore be built
  on the other network's default base, so upgrade a mixed box one network at a
  time. A target whose config does not load uses the compiled defaults for its
  config values, but sets no network of its own, so its providers follow the
  network the last successful load set (mainnet when none has loaded). A box
  of nodes on one network is unaffected.
- **What the source scan covers.** `TestNoNetworkValueOutsideTheTable`
  (`internal/chainnet/scan_test.go`) fails if a string literal, an integer
  literal or a package-qualified name from its lists appears in a non-test Go
  file under `internal/` or `cmd/` other than the table. It also applies
  address rules: the network flag of a go-sdk address constructor
  (`script.NewAddressFromPublicKey`, `NewAddressFromPublicKeyHash`,
  `NewAddressFromPublicKeyString`, `NewAddressFromPublicKeyWithCompression`)
  or of `p2pkh.Decode`, called directly or through a variable the same file
  binds to one, must be a call of a method named `MainnetAddresses()` with no
  arguments, the table's helper (the scan checks the method name, not its
  receiver's type); any other argument (a literal, a constant, a variable or
  an expression) fails. The
  go-sdk helpers that build a mainnet address on their own are refused: a
  zero-argument `.Address()` or `.Addresses()` call (`(*script.Script)`'s) in a
  file that imports go-sdk, and bip32's `GetAddressFromHDKey`,
  `GetAddressStringFromHDKey` and `GetAddressesForPath`. It is a literal scan,
  so it does not see: the `"main"` and `"test"` labels, a literal split across
  an expression (`"/v1/bsv/" + "main"`), numeric constants such as a version
  byte or compact bits (`0x6f`, `0x1d00ffff`), dot-imports, an address
  function passed as a value or bound to a variable in another file, a method
  value such as `s.Address` without the call, or any file outside `internal/`
  and `cmd/` (for example under `pkg/`). Having no type information, the
  `.Address()` rule also refuses a zero-argument method of that name on any
  other type in such a file. A new per-network value
  belongs in the table, and a reviewer should look for these shapes.
- **Provider sources.** The testnet WhatsOnChain base
  `https://api.whatsonchain.com/v1/bsv/test` is the one go-wallet-toolbox
  (`defs/network_endpoints.go`, WhatsOnChain enabled for `test`), go-sdk
  (`chaintracker.WhatsOnChain`, `TestNet = "test"`) and the BSV Association's
  Teranode (the real-header test data) use, so Anvil keeps it as the testnet
  default. The testnet ARC base and Bitails base match go-wallet-toolbox's
  constants (`defs/services.go` `ArcTestURL`,
  `services/internal/bitails/constants.go` `TestnetURL`). UNCERTAIN: no
  provider documentation was read for them.
- **The testnet ARC token.** go-wallet-toolbox pairs `arc-test.taal.com` with a
  public token (`ArcTestToken`). Anvil sends no token by default: with
  `arc.api_key` empty its ARC client sends no `Authorization` header. Whether
  TAAL's testnet ARC answers such a request or refuses it (401) is UNCERTAIN.
  If it refuses, the broadcast walk moves on to its other broadcasters; set
  `arc.api_key` to a TAAL testnet token to use it.
