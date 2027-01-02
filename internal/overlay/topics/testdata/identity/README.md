# Identity publication fixture

`published.hex` is a raw transaction carrying one identity output.
`revealed.json` lists the exact UTF-8 values the public keyring reveals.
The certificate also contains an encrypted field without a public keyring entry.

The generator calls `IdentityClient.publiclyRevealAttributes` from ts-sdk
`9e3ede6b6302480005259ca36cbc73d9b6509d53`
(`src/identity/IdentityClient.ts:47-118`). The test wallet supplies the
keyring through `MasterCertificate.createKeyringForVerifier`
(`src/auth/certificates/MasterCertificate.ts:148-201`).
Its offline `createAction` captures the published locking script in a
transaction with a synthetic input and stops before broadcasting.
The subject and certifier keys are generated for the fixture and discarded.

Tools used were Node.js 22.23.4 with default collation locale `en-US`,
npm 10.9.9, and TypeScript 6.0.3.
From the repository root, generate a fresh vector with these commands.
Fresh keys and encryption randomness produce different transaction bytes.

The additional vectors exercise `Label` next to `display` and `hidden`, an
all-zero type, and mixed case and punctuation. The mixed-order vector also
uses a nonzero revocation outpoint and two distinct field names that compare
equal under the pinned SDK's stable collation. The negative vectors change a
signed field or append an invalid last value under a duplicate name, then
re-sign the PushDrop payload with the subject key. The truncated UTF-8 vector
replaces the bytes of a field name with `E2 82` and likewise re-signs the payload.
The generator checks the payload signature and the certificate verdict with the
pinned SDK. For the truncated sequence it checks that `Utils.toUTF8` yields one
replacement character before parsing.

The field-order vectors include two certificates that verify in the SDK and
fall outside Anvil's supported order. Node with ICU 78.3 in `en-US` signs
`display, ℏ, ḥ` (U+210F, then U+1E25). In `da-DK` it signs
`display, hidden, aa`. The BRC-169 §4.1 handle certificates admit with
`domain, handle` in either locale. The `handle-username` vector adds the
revealed `userName` field from Anvil's launch profile. The `lowercase` vector admits with
`alpha, beta, zeta` in both UTF-8 byte and CLDR root order.

The SDK verifies the `AQ==` short-type vector. Anvil refuses that signature.
The type is outside the width in BRC-52 §Primitive Types. The repeated-container vectors prepend an
extra object before the signed `fields` or published `keyring`. The generator
checks that `JSON.parse` discards the earlier object and that the SDK verifies
and decrypts the resulting certificate. Each new JSON file records the SDK
result for its exact transaction ID, the locale, the field order and the
revealed values. `--locale` checks the locale Node actually selected from
the environment.

```sh
export PATH=/home/robert/.nvm/versions/node/v22.23.4/bin:$PATH
fixture_dir="$PWD/internal/overlay/topics/testdata/identity"
ts_sdk=/home/robert/Documents/BRC100-MCP/lib/sources/ts-sdk
fixture_sdk=$(mktemp -d "$TMPDIR/identity-ts-sdk.XXXXXX")
git -C "$ts_sdk" archive 9e3ede6b6302480005259ca36cbc73d9b6509d53 | tar -x -C "$fixture_sdk"
cp "$fixture_dir/generate.ts" "$fixture_sdk/"
(
  cd "$fixture_sdk" || exit
  npm ci --cache /home/robert/.npm --no-audit --prefer-offline &&
    node node_modules/typescript/bin/tsc -p tsconfig.esm.json || exit
  node --disable-warning=ExperimentalWarning generate.ts "$fixture_dir/published.hex" "$fixture_dir/revealed.json" || exit
  for variant in label zero-type mixed-order neither-order duplicate-field truncated-utf8; do
    node --disable-warning=ExperimentalWarning generate.ts "$fixture_dir/$variant.hex" "$fixture_sdk/$variant.json" "$variant" || exit
  done
  cmp "$fixture_dir/revealed.json" "$fixture_sdk/zero-type.json" &&
    cmp "$fixture_dir/revealed.json" "$fixture_sdk/truncated-utf8.json" &&
    cp "$fixture_sdk/label.json" "$fixture_sdk/mixed-order.json" "$fixture_dir/"
)
```

For the field-order, short-type and repeated-container vectors, run these
commands in the same built SDK directory before removing it.

```sh
(
  cd "$fixture_sdk" || exit
  set -e
  LC_ALL=en_US.UTF-8 node --disable-warning=ExperimentalWarning generate.ts "$fixture_dir/d-3.0-4-profile-boundary-unicode-en-us.hex" "$fixture_dir/d-3.0-4-profile-boundary-unicode-en-us.json" unicode-en-us --locale en-US
  LC_ALL=da_DK.UTF-8 node --disable-warning=ExperimentalWarning generate.ts "$fixture_dir/d-3.0-4-profile-boundary-danish-aa.hex" "$fixture_dir/d-3.0-4-profile-boundary-danish-aa.json" danish-aa --locale da-DK
  LC_ALL=en_US.UTF-8 node --disable-warning=ExperimentalWarning generate.ts "$fixture_dir/handle-en-us.hex" "$fixture_dir/handle-en-us.json" handle --locale en-US
  LC_ALL=da_DK.UTF-8 node --disable-warning=ExperimentalWarning generate.ts "$fixture_dir/handle-da-dk.hex" "$fixture_dir/handle-da-dk.json" handle --locale da-DK
  LC_ALL=en_US.UTF-8 node --disable-warning=ExperimentalWarning generate.ts "$fixture_dir/handle-username.hex" "$fixture_dir/handle-username.json" handle-username --locale en-US
  for variant in lowercase short-type repeated-fields repeated-keyring; do
    LC_ALL=en_US.UTF-8 node --disable-warning=ExperimentalWarning generate.ts "$fixture_dir/$variant.hex" "$fixture_dir/$variant.json" "$variant" --locale en-US
  done
)
rm -rf -- "$fixture_sdk"
```
