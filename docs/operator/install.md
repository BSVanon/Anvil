# Install

Run a fresh installation from the release installer. It verifies the release
binary's SHA-256 before starting the guided `anvil deploy` flow. A machine
that already has Anvil installed instead runs its installed `anvil upgrade`;
use that command for every later rollout.

## Unattended gateway (from v3.8.0)

For a host with no terminal, put every guided answer in the environment and
pass normal deployment settings after `--`. The `--set` flags apply before the
first configuration is written. The signed automatic-upgrade timer is always
installed and enabled; `--auto-update` sets the initial desired policy to on
after a healthy deployment. Without the flag, the initial policy is off.

```bash
curl -fsSL <install-url> | sudo ANVIL_UNATTENDED=1 ANVIL_MODE=gateway ANVIL_API_HOST=… bash -s -- --set 'api.operator_keys=["<your-identity-key>"]' --set content.tx_folder=/var/lib/anvil/tx --auto-update
```

Use `ANVIL_API_IPS` or `--api-ips` to supply a comma-separated list of up to
four public IPs, or use `auto` to save the public IPv4 and stable public IPv6
addresses found on the server's interfaces. A server behind 1:1 NAT can
supply its public IPs explicitly. Unattended gateway mode requires an API
host or API IPs.

See [IP-only gateway](gateway.md#ip-only-gateway) for HTTPS and peer setup.

Replace `<your-identity-key>` with your own compressed identity public key (66
hex characters). The identity WIF is never printed. Back up the `.env` file path reported by
the guided flow. Gateway mode skips funding because it does not spend from its
node wallet.

## Data directory ownership

`anvil deploy` gives the node's data directory to the `anvil` user with its own
walk (never following a symlink). A file with more than one hard link is left
as it is and named on standard error, and again after a successful guided
install; check where its other links lead, then change its owner by hand. One
walk may take at most `--ownership-timeout` (default `30m`, a Go duration such
as `90m`). Past it deploy stops and leaves `node-<x>.ownership-pending` beside
the node's config; run the same `anvil deploy` command again (with a longer
`--ownership-timeout` if the tree is very large) and it walks again without
rewriting the config, then removes the marker. If you fix the ownership by hand
instead, delete the marker too, or the next `anvil deploy` or `install.sh`
re-run walks again and restarts the node. See
[Local credential safety](admin-api.md#local-credential-safety-v3102).

## Automatic updates

The unit must start the node with `-config <absolute path>`, as the generated unit does.

Release discovery defaults to `upgrade.discovery = "hosted_then_chain"`.
The hosted signed release is used when it answers successfully; a network
failure, non-success response, malformed answer, or failed compiled-key
signature check starts a bounded confirmed-history scan at
`upgrade.discovery_address`. An answer that is valid but already current does
not start the fallback. Set the value to `hosted` for the hosted source only,
or `chain` for the chain scan only. Manual `anvil upgrade` follows the same
choice when installing `latest`; pass `-config PATH` when selecting a
particular node configuration.

For an automatic root run, an invalid node configuration falls back to the
compiled discovery defaults. The last-run status records
`discovery_config_status = "invalid_defaulted"`; it never copies the malformed
value into status text. Manual config loading remains strict.

The chain scan has one five-minute overall budget. Within it, discovery reads
at most 10 history pages, asks for at most 1,000 entries per page, and examines
at most 8,000 entries in total. Each history response is capped at 1 MiB and
each cursor at 16 KiB. It fetches at most 256 candidate transactions. Each
candidate is capped at 128 KiB of decoded bytes; the corresponding encoded
response read is capped at 262,146 bytes.

The scan reports its entry count, oldest height, claimed tip, fixed skip
counts, `incomplete`, and `incomplete_bound`. An incomplete page, entry, or
candidate-bound scan names `page_bound`, `entry_bound`, or `candidate_bound`;
any selected release is still the highest valid stable version in the portion
actually scanned. Unrelated transactions sent to the discovery address can use
all 256 candidate fetches and hide a newer release. They can never cause an
installation: only a manifest with a valid compiled-key signature enters
selection. When that traffic exhausts the budget, output reports an incomplete
`candidate_bound` scan instead of presenting a bare `none_found`. If a named
manifest is outside the visible scan, use
`sudo anvil upgrade --from-chain <txid>` to install that manifest transaction
directly through the same signature and content verification.

`conflict` means the highest version has two different manifests with valid
compiled-key signatures. In that case nothing is selected or installed, and
discovery does not fall back to a lower version. A conflict below the selected
version is reported but does not block it. The index can omit or delay a
release, but it cannot make an unsigned release installable.

Use `sudo anvil upgrade auto on [--delay D]` or `off` to set one policy for all
nodes on a host. The default delay is 24 hours and the allowed range is zero
through 720 hours. The commands leave the root scheduler installed. Operators
can make the same policy change for one node with `PATCH /admin/upgrade`, and
can compare desired policy with the latest root observation through
`GET /admin/upgrade` or `sudo anvil upgrade auto status --json`.

The observation keeps its existing `outcome`. It can also include `result`
with the precise state, `eligible_at` with the RFC3339 eligibility time when
known, and `message` with a fixed explanation. The detail fields can be
absent, for example after an interrupted write. The results are
`waiting_delay`, `waiting`, `backing_off`, `held_major`, `skipped`, `failed`,
`needs_attention`, `installed`, `up_to_date`, and `off`. The text form of
`anvil upgrade auto status` prints the same details. `eligible_at` reflects
the scheduler's actual decision. For a positive delay, the scheduler clamps
a future publication date to the time of the decision before applying the
first-seen time and delay.

When the current desired policy matches a fresh root observation waiting for
the newest known release on the running major version, doctor reports
“installs automatically after <eligible_at>” or
“installs automatically at the next timer run” when the time is unknown.
This update check passes. For an available update, doctor falls back to the
`run: sudo anvil upgrade` hint when the waiting result is absent, automatic
updates are off, or the observation reports a failure, backoff, need for
attention, skip, or major-version hold. Doctor can use the root's held
release when the release probe is unavailable or reports the running
version. The operator doctor API reports the same advice in its
`version.latest_release` row.

The newest valid desired file on the host wins, including its release delay.
When two files have the same `updated_at`, off wins; files with the same choice
then break the tie by service name. An accepted off stops an automatic run that
has not replaced the binary. A run that has already replaced the binary
finishes its restart, health-check, and rollback work. Every successful
`PATCH /admin/upgrade` reply states this boundary in its
`Automatic-Update-Effect` header. Root stages the new binary and backs up the
old one first, then holds the same per-node desired-state locks as the API
across the final policy read and binary rename. A PATCH therefore returns
either before a refusing read or after the rename. The policy can only
enable or delay the signed-release upgrade path; a node
cannot choose a command, download location, signing key, or binary. Deploying
or redeploying a node records an off policy for that node unless
`--auto-update` is given, and that newest file therefore becomes the host
policy.

For every release newer than the running version, the root timer records when
this host first saw its tag. Eligibility is
`max(published_at, first_seen) + delay`; a provider time later than the current
decision is treated as the decision time. Thus a provider time can delay an
upgrade but cannot shorten the locally observed delay. Missing or malformed
first-sight state starts the delay again, while a zero delay remains immediate.
The state keeps at most 16 newer tags and evicts the oldest first.

Automatic updates recognize a unit by the values systemd actually runs it
with, not by whether it has drop-ins. Root asks `systemctl show` for a fixed
list of properties and compares them with the unit file it manages:

Recognition covers the complete rendered identity and sandbox baseline.

- a node unit loads from that file with no pending `daemon-reload`, runs as
  `User=anvil` and `Group=anvil`, has exactly the rendered main and lock-doctor
  commands and environment file, and matches the rendered working directory,
  `ProtectSystem`, `ProtectHome`, `NoNewPrivileges`, `PrivateTmp`, writable
  data directory, capabilities, and empty dynamic-user, supplementary-group,
  post-command, state-directory, extension-directory, mount and image fields;
- the scheduler service runs as root with root's full authority, as before
  v3.9.0. A capability bounding set on it is not judged, since it can only
  remove authority. An added command, identity, environment, filesystem,
  mount, or ambient-capability authority still makes it unrecognized. Vendor
  hardening may set `ProtectHome`, `PrivateTmp`, and `NoNewPrivileges` to
  either `no` or `yes`; `ProtectSystem` remains `no`;
- the scheduler timer starts the scheduler service hourly and on no other
  schedule.

During `sudo anvil upgrade`, the installed v3.8.0 process performs the rewrite
helpers it knows and the new binary then runs `doctor --yes`. Before automatic
units are recognized, v3.9.0 idempotently brings historical node unit files to
the rendered hook, `PrivateTmp`, capability-reset, and gateway bind-capability
shape and runs `daemon-reload`. These rewrites change the unit file only. The
loaded unit is what recognition judges and what the automatic updater later
restarts; the already running process adopts the rewritten settings only at its
next restart.

A drop-in is accepted when these values still match, wherever systemd finds
it: per unit, by name prefix, or type-wide (`service.d`, `timer.d`), in any
systemd unit directory, including runtime ones and those that `systemctl edit`
or `systemctl set-property` create. The `private-tmp.conf` drop-in that
`anvil doctor` writes is one such drop-in. `anvil doctor` lists every drop-in
systemd applies to these units, as information. When a value differs, doctor
names it. For a node unit, the root scheduler then ignores that node's policy,
`auto on`, `auto off` and the migration write no policy for that node (and
fail when no node is recognized), deploy reports the node, and its browser
switch answers `unit_unrecognized`. For the scheduler service or timer,
`auto on`, `auto off` and the migration fail (`auto off` still records the off
policy first), deploy starts the nodes and then fails at its automatic-update
step, and `sudo anvil upgrade` installs the new release but reports the
refusal as a follow-up. A type-wide `service.d` drop-in also applies to the
scheduler service, so one that sets `User` or changes `ExecStart` stops
automatic updates.

## Root doctor observation timer (v3.10.2)

Deploy and `sudo anvil upgrade` (through its `doctor --yes` run) install, refresh
and enable two more root units, the same way as the automatic-update units:

- `anvil_doctor_observe.service`: a root `oneshot` that runs
  `/usr/local/bin/anvil doctor --write-root-observation` with
  `ProtectSystem=strict`, `ReadWritePaths=/run/anvil_doctor` (created by
  `RuntimeDirectory=anvil_doctor`, mode 0755, kept between runs),
  `NoNewPrivileges=yes`, `PrivateTmp=yes` and a 5-minute start limit. It only
  observes: it never signals a process, restarts a unit or changes a file other
  than its own observation files;
- `anvil_doctor_observe.timer`: starts it 1 minute after the timer is enabled
  and 2 minutes after boot, then every 15 minutes, with up to 60 seconds of
  random delay.

Both files start with the line
`# Managed by anvil (doctor observation). Do not edit.` A root-owned unit at
either name that starts with that line is anvil's own: a later release replaces
it even when its text differs, so a release can change the units. A unit file
at either name without that first line, or that systemd runs as another user or
with another command, is refused and left alone; the deploy or upgrade continues
and prints the refusal. A box that already has both units, enabled, sees no
change. The names use an underscore so that no `anvil-*.service` step treats the
observer as a node.

The first rows do not wait for the timer: right after the units are installed,
deploy writes every node's file once, and the upgrade's `doctor --yes` run does
the same when it finishes. During an automatic upgrade, this repair run
writes the observation once. A separate doctor report supplies the section,
ID, and status of each non-OK check to the journal. Non-OK checks for individual
side-cars use `id=sidecar.configured_entry`. The state-file check uses
`id=sidecar.state_file`. The journal also shows
the operation and error class if installing the observation units or writing
the observation fails. Run `sudo anvil doctor` for details. A manual
`sudo anvil doctor` run writes the observation files when it finishes. A run checks before it writes: it
leaves a file alone when a run that started up to 15 minutes after it has
already written it. A file dated further ahead (a clock set back) is replaced,
and a run that checks just before a later run writes can still overwrite that
file; the next run replaces it. A run also removes temp files a crashed run left in
`/run/anvil_doctor` once they are an hour old. See the
[API reference](../API_REFERENCE.md) for the rows the files fill.

After a rollback to a release older than v3.10.2 (or a manual downgrade), the
timer stays enabled, but the older binary does not know
`--write-root-observation`, so `anvil_doctor_observe.service` fails every 15
minutes. It changes nothing; to stop it until the node is upgraded again, run
`sudo systemctl disable --now anvil_doctor_observe.timer`. The next
`sudo anvil upgrade` enables it again.

### Downgrading after saving v3.10.2 settings

v3.10.1 and earlier read the settings overlay strictly: one key they do not
know makes them ignore the **whole** overlay, so every override saved with
`anvil config set` (`mesh.closed` and the proxy settings included) is lost, not
only the new key. Before a manual downgrade to v3.10.1 or earlier, remove each
of these v3.10.2 keys that you set, for each node:

- `certgate.payments.paths`
- `envelopes.max_topic_bytes`
- `mesh.connection_log_max_bytes`
- `node.settings_restart_hour`
- `ops.alert_label`
- `ops.alert_webhook_url`
- `ops.peer_silence_after`
- `ops.root_observation`
- `ops.watch_peers`
- `overlay.gasp_max_run_bytes`
- `overlay.uhrp_legacy_admit`
- `sidecar.events_max`
- `sidecar.events_queue`
- `sidecar.events_retention_days`
- `wallet.node_post_alarm_blocks`

Run `sudo anvil config unset -config /etc/anvil/node-<x>.toml <key>` for each.
`sudo anvil upgrade --version <older release> --force` prints this list for each
node that holds any of these keys, with the exact commands, before it installs
anything; it does not stop (a downgrade already needs `--force`). A downgrade
through `--from-chain` or the automatic updater does not print it. A target
older than v3.10.1 is judged by the v3.10.1 snapshot of settable keys, so a key
added in v3.10.1 or earlier is not named in the warning. Keys set in
the base TOML do not drop the overlay, but v3.10.1 reads them loosely: it ignores
an unknown key silently in most sections, warns about an unknown `[content]` key,
and refuses to start on an unknown `[channels]` or `[net]` key. A v3.10.2-only
key in the base TOML therefore has no effect on v3.10.1 (it is ignored without a
word) unless it sits in `[channels]` or `[net]`; remove it from the base TOML too
before a downgrade if the node should not carry it.

When `systemctl show` fails for one `anvil-*.service` unit (the command errors,
times out, or answers too much or unusably), root refuses that unit with the
reason `unit_query_failed` ("systemd could not report the unit"), and the
effect depends on what the unit is on disk:

- A helper unit (its files show a command that is clearly not an Anvil node)
  is refused alone, like any unit root does not recognize. Every node on the
  box is still judged and its policy still read, so a broken helper no longer
  stops automatic updates for the rest.
- A node unit, or any unit root cannot tell from its files, stops automatic
  install for the whole box for that run, as before: its stored policy (an
  off, say) is unknown and the binary is shared. The failure now names the
  unit. Every other unit's reason is still reported.

`anvil doctor` names the unit and the reason in the automatic-update
desired-state row, which stays unhealthy until the unit can be queried again,
and `sudo anvil upgrade auto run` prints the unit and reason on standard
error. Fix the unit or systemd, then run `sudo anvil doctor`. The node's own
API keeps its last recorded check for that unit until root can query it again.
Updating stays `sudo anvil upgrade`. An unreadable unit directory still fails
the whole scan, because there is no unit to name.

The automatic upgrade journal gives the post-upgrade doctor outcome and the
section, check ID and status of each non-OK result. Run
`sudo anvil doctor` for the detailed report. A manual `sudo anvil upgrade`
prints the doctor repair output in the terminal.

After rolling back to an older release, the newer scheduler unit fails
harmlessly because the older binary does not recognize its policy marker. Run
`sudo anvil upgrade auto on` or `sudo anvil upgrade auto off` with the older
binary to restore that release's scheduler format. An older release's `off`
removes the scheduler units, while this release's `auto off` keeps them. So
when the root install marker proves this release installed the scheduler but
neither scheduler unit remains, the next `sudo anvil upgrade` (or `sudo anvil
doctor --yes`) treats an effective on policy as an older release's off choice:
it records every recognized node off, dated after every existing policy,
restores the scheduler units, and doctor says what it did. Without the marker,
absent units are a fresh partial install: a valid policy is preserved and only
a node without policy is written off. Run
`sudo anvil upgrade auto on` to turn updates back on. Deploy installs or
confirms the scheduler units before it writes an on policy, so a deploy that
fails partway cannot leave an on policy without its units. When only some
nodes have a policy, as after an `auto on` that failed partway, each node
without one is written off without overriding the others.

Immediately after a self-upgrade, an observation's `running_version` is the
version that started the upgrade. The next scheduled check records the newly
running version.

If a deployment requested automatic updates but a node fails its health check,
deployment records the policy as off. `anvil doctor` checks scheduler
installation, policy safety and agreement, observation freshness, trusted-key
availability, and whether the observed generation has caught up. When it
repairs a node with no desired policy, it writes that node off without
overriding a valid policy on another node, and names each such node.
