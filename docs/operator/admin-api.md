# Admin API

The admin API mirrors operations that the unprivileged node process can safely
perform. Authenticate with BRC-31 using an identity listed in
`api.operator_keys`, or with the node's operator token. Missing authentication
returns 401; an authenticated BRC-31 identity that is not listed returns 403.

The API provides node and doctor status, effective settings, restart requests,
gateway sites, gateway peer settings, and read-only automatic-update status
under `/admin/`. `PATCH /admin/settings` writes only the data-directory overlay.
Operator identities changed through the API apply immediately. Changes made by
`anvil config set` or `anvil config unset` apply within five seconds without a
restart. An empty operator identity list can only be set from the CLI. Other
settings report that they apply on restart.

For automation, these CLI reads have stable machine output:

- `anvil gateway site list --json`
- `anvil gateway peer list --json`
- `anvil doctor --no-fix --json`

`GET /admin/node` is a superset of `anvil info --json`; `identity_key` is the
parity field. `GET /admin/doctor` is a superset of
`anvil doctor --no-fix --json`. The route's `config_warnings` are the warnings
of the configuration the daemon loaded when it started; the CLI's `warnings` are
those of the configuration on disk now. They match exactly while the configuration
is unchanged since the daemon started. After a live edit, `runtime_warnings`
reports a rejected settings generation, and a restart brings the two back in line.
`runtime_warnings` holds daemon-only findings. The route also includes `healthy`
and `checks`.

These root-owned operations remain CLI-only:

- `anvil upgrade` and `anvil upgrade auto on|off|run`
- `anvil identity export|import`
- `anvil deploy`
- `anvil overlay-migrate` and `anvil prune-ads` while the daemon is stopped
- root-only settings keys
- `anvil release` maintainer commands
