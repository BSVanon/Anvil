# Releasing Anvil

How to cut a release with verified install. Every release must follow this process so the one-liner install stays secure.

## Supply chain security model

The install script (`scripts/install.sh`) is served from GitHub, not from a VPS. This means:

- **Compromising the VPS does not compromise the installer.** The script URL points at `raw.githubusercontent.com` at a specific tag, which is immutable.
- **The binary is verified.** The install script downloads both the binary and `checksums.txt` from the same GitHub Release, then verifies SHA256 before executing.
- **Signing-capable upgrades verify a release signature.** A version with signed-release support verifies the release tag and `checksums.txt` against a compiled-in public key before accepting the binary. The signing key may be held in a wallet or offline key file, so a GitHub account takeover alone cannot get a tampered binary installed by `anvil upgrade` from such a version.
- **All source is public.** Anyone can audit the script, build from source, and verify the binary matches.

First installation still trusts its delivery channel. For later signing-capable upgrades, an attacker must compromise both GitHub delivery and the wallet-held or offline release-signing key to install a tampered binary.

## Release steps

### 1. Bump version

Edit `internal/version/version.go`:

```go
const Version = "X.Y.Z"
```

Optionally move the header checkpoint in `internal/headers/rules.go` forward to a block at least 1,000 deep, following the steps in the comment above it, and update the tests that depend on it (the comment lists them).

### 2. Enroll a signing key before building

The primary signing path uses a BRC-100 desktop wallet such as BSV Desktop.
In BSV Desktop 3.3.1, a 12-word recovery-phrase wallet works and asks for no
password. An older password-login wallet asks for its password. A wallet
restored from a private key is a single-key wallet and cannot make privileged
signatures; use the offline key file path below instead.

Before every `wallet-key` or `sign --wallet` command:

- Confirm that the listener on `127.0.0.1:3321` is BSV Desktop: on Linux run
  `ss -ltnp 'sport = :3321'`; on macOS run
  `lsof -nP -iTCP:3321 -sTCP:LISTEN`.
- Revoke existing `anvil-release` access at **Dashboard → Apps → anvil-release**
  so the next request must show a prompt.
- Approve only a request from `anvil-release` for protocol `anvil release signing`.
  Stop if no prompt appears.

For one-time wallet enrollment, run:

```bash
anvil release wallet-key
```

Check that `wallet identity key` matches the identity BSV Desktop shows under
**Settings → Identity**. Record the `release signing key`, put it in
`internal/release/keys.go`, then revoke the approval. Build the binary and
confirm that `anvil release keys` prints exactly that key.

The offline WIF-file alternative also enrolls its key before the build: on an
offline machine, run `anvil release keygen --out FILE`, record the printed
public key in `internal/release/keys.go`, and keep the private-key file offline.

### 3. Build release binaries + checksums

```bash
make release
```

This produces:
- `dist/anvil-linux-amd64`
- `dist/anvil-linux-arm64`
- `dist/checksums.txt` (SHA256 hashes of both binaries)

### 4. Verify checksums match

```bash
cd dist && sha256sum -c checksums.txt
```

### 5. Sign and verify the checksum manifest

For each wallet-signed release, do the pre-command listener, revocation, and
prompt check above. Then run:

```bash
anvil release sign --wallet --tag vX.Y.Z [--out FILE] [--force] checksums.txt
```

Approve only if the wallet prompt matches the reason printed by the command.
After signing, revoke the `anvil-release` approval again.

For the enrolled offline WIF file, copy `checksums.txt` to the offline machine
and run:

```bash
anvil release sign --key <file> --tag vX.Y.Z [--out FILE] [--force] checksums.txt
```

Without `--out`, the signature is `checksums.txt.sig`; use `--force` only to
replace an existing signature. Copy only `checksums.txt.sig` (or the selected
output file) back to `dist/`. Never put the WIF in this repository (or any
repository); the later `git add -A` would otherwise stage it.

Verify with the built binary and its compiled-in keys, without `--key`:

```bash
dist/anvil-linux-amd64 release verify --tag vX.Y.Z dist/checksums.txt dist/checksums.txt.sig
```

Use the host-native release binary if the release host is not amd64.

### 6. Publish the signed release on chain

Use a separate, disposable funding key. Never fund or pass the wallet-held or offline release-signing key.

1. Plan the transactions and print the exact funding requirement:
   ```bash
   anvil release publish --tag vX.Y.Z --dir dist --funding-key <funding-key-file>
   ```
2. Send the printed number of satoshis to the printed funding address. The funding address must be separate from the release-signing key.
3. Publish using the funding transaction from that payment:
   ```bash
   anvil release publish --tag vX.Y.Z --dir dist --funding-key <funding-key-file> --funding-tx <txid>
   ```
4. Verify the resulting manifest and all binaries:
   ```bash
   anvil release verify-chain <manifest-txid>
   ```
5. Put the manifest txid in the GitHub release notes.

`anvil release publish` accepts `--sat-per-kb N` to set the fee rate,
`--change-address ADDRESS` for change, `--work DIR` for its private working
files, and `--config FILE` to use that node TOML's broadcaster list (and its
first ARC policy when selecting a rate). `--part-size N` sets compressed bytes
per part; it accepts 1,000 through 400,000 and defaults to 400,000. A smaller
part size increases the transaction count. A binary may have at most 1,024
parts; if it does not fit, the command reports the smallest part size that
does. The plan prints `part size`, and its `next:` command retains both the
part size and work directory.

Publishing keeps `publish-journal.json` and `publish-transactions/` under
`--work`, which defaults to `<dir>/onchain-<tag>`. On Unix, this directory and
its transaction directory must be private and owned by the effective user;
otherwise publishing is refused. The journal is authenticated with the funding
key. If an interruption leaves work behind, rerun the same command with the
original `--funding-tx`: it resumes from that journal without rebuilding or
re-signing. A different `--part-size` or any other conflicting publish flag is
refused. An interrupted publish can leave `.publish-write-*` temporary files in
the work directory; later runs ignore them, and they can be deleted while no
publish is running. Before broadcasting (including on resume), confirmation names the
release and manifest txid, the pending transaction count, and the exact
satoshis still to spend.

### 7. Update every hardcoded version/install pin

The `Version` constant from step 1 is the single source of truth for the
running binary, but these files separately hardcode the release tag as a
literal string and are not derived from it. Find them with
`git grep -n "<previous version, e.g. 3.4.0>"` and update each by hand so all
of them point at the same new `vX.Y.Z` tag:

- **`README.md`** — the one-liner install command in the "Install" section, and the fully unattended example further down (its curl line ends in `\`):
  ```bash
  curl -fsSL https://raw.githubusercontent.com/BSVanon/Anvil/vX.Y.Z/scripts/install.sh | sudo bash
  ```
- **`scripts/install.sh`** — the same one-liner, in the "Secure install" comment near the top of the file.
- **`docs/operator/gateway.md`** — the gateway-install one-liner in its "Install" section.
- **`RELEASING.md`** (this file) — the "For operators who want maximum security" section below hardcodes a pinned curl one-liner and a `git checkout` example; both must track the release you're cutting, not stay on the previous one.

Steps 8–10 below keep the `vX.Y.Z` placeholder because they describe the release process itself, not a specific file to edit.

### 8. Commit, tag, push

```bash
git add -A
git commit -m "Bump version to X.Y.Z"
git tag -a vX.Y.Z -m "vX.Y.Z: <summary>"
git push origin main --tags
```

### 9. Create GitHub Release

```bash
gh release create vX.Y.Z dist/anvil-linux-amd64 dist/anvil-linux-arm64 dist/checksums.txt dist/checksums.txt.sig \
  --title "vX.Y.Z" \
  --notes "Release notes here (on-chain manifest: <manifest-txid>)"
```

Upload all four files: both binaries, `checksums.txt`, and `checksums.txt.sig`.

### 10. Verify the install works

On a clean machine (or VM):

```bash
curl -fsSL https://raw.githubusercontent.com/BSVanon/Anvil/vX.Y.Z/scripts/install.sh | sudo bash
```

The installer should show `✓ SHA256 verified` during step 1.

## What the install script does

1. Detects architecture (amd64 or arm64)
2. Downloads binary from `github.com/BSVanon/Anvil/releases/download/vX.Y.Z/anvil-linux-{arch}`
3. Downloads `checksums.txt` from the same release
4. Extracts expected SHA256 for the architecture, computes actual SHA256, compares
5. Aborts with error if mismatch (possible tampering)
6. If verified, installs binary, runs `anvil deploy`, starts systemd service

## For operators who want maximum security

Pin to a specific tag (immutable on GitHub):

```bash
curl -fsSL https://raw.githubusercontent.com/BSVanon/Anvil/v3.10.2/scripts/install.sh | sudo bash
```

Or clone and build from source:

```bash
git clone https://github.com/BSVanon/Anvil.git
cd Anvil
git checkout v3.10.2
make build
sudo ./anvil deploy --nodes a --seed wss://node.example.com/mesh
```
