# Install

Run a fresh installation from the release installer. It verifies the release
binary's SHA-256 before starting the guided `anvil deploy` flow. A machine
that already has Anvil installed instead runs its installed `anvil upgrade`;
use that command for every later rollout.

## Unattended gateway (from v3.8.0)

For a host with no terminal, put every guided answer in the environment and
pass normal deployment settings after `--`. The `--set` flags apply before the
first configuration is written, and `--auto-update` enables the existing
signed automatic-upgrade timer after a healthy deployment.

```bash
curl -fsSL <install-url> | sudo ANVIL_UNATTENDED=1 ANVIL_MODE=gateway ANVIL_API_HOST=… bash -s -- --set 'api.operator_keys=["0279be667ef9dcbbac55a06295ce870b07029bfcdb2dce28d959f2815b16f81798"]' --set content.tx_folder=/var/lib/anvil/tx --auto-update
```

The identity WIF is never printed. Back up the `.env` file path reported by
the guided flow. Gateway mode skips funding because it does not spend from its
node wallet.
