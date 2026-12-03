package main

import (
	"context"
	"testing"
)

// These are verbatim systemctl show blocks from Debian 13 with systemd 257.
const systemd257NodeUnit = `[Unit]
Description=Anvil Prime (seed node)
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
User=anvil
Group=anvil
WorkingDirectory=/opt/anvil
# Pre-start self-heal: kill any orphan anvil processes that would hold
# LevelDB LOCK files and prevent this service instance from starting.
# Failure here must NOT block startup — runLocksOnly exits 0 even if
# the scan errors, so ExecStartPre never triggers a crash loop itself.
ExecStartPre=/opt/anvil/anvil doctor --locks-only
ExecStart=/opt/anvil/anvil -config /etc/anvil/node-a.toml
EnvironmentFile=/etc/anvil/node-a.env
Restart=on-failure
RestartSec=5
KillMode=control-group
KillSignal=SIGTERM
TimeoutStopSec=30
FinalKillSignal=SIGKILL
# Start with no capabilities. Gateway mode adds only bind-service below.
CapabilityBoundingSet=
LimitNOFILE=65536

# Security hardening
ProtectSystem=strict
ProtectHome=true
ReadWritePaths=/var/lib/anvil
NoNewPrivileges=true
# Private /tmp: wallet-toolbox's SQLite needs a writable temp dir for
# sort/temp-table ops on larger wallet DBs. Without this, ProtectSystem=strict
# makes /tmp read-only and SQLite returns "disk I/O error: permission denied"
# during CreateAction calls. Discovered in v3.0.0 production (anvil-a 443MB
# wallet); fix shipped in v3.0.1.
PrivateTmp=true

[Install]
WantedBy=multi-user.target
`

const systemd257NodeShow = `ExecStartPre={ path=/opt/anvil/anvil ; argv[]=/opt/anvil/anvil doctor --locks-only ; ignore_errors=no ; start_time=[Thu 2026-12-03 13:35:10 UTC] ; stop_time=[Thu 2026-12-03 13:35:10 UTC] ; pid=974 ; code=exited ; status=0 }
ExecStart={ path=/opt/anvil/anvil ; argv[]=/opt/anvil/anvil -config /etc/anvil/node-a.toml ; ignore_errors=no ; start_time=[Thu 2026-12-03 13:35:10 UTC] ; stop_time=[n/a] ; pid=985 ; code=(null) ; status=0/0 }
ExecStartEx={ path=/opt/anvil/anvil ; argv[]=/opt/anvil/anvil -config /etc/anvil/node-a.toml ; flags= ; start_time=[Thu 2026-12-03 13:35:10 UTC] ; stop_time=[n/a] ; pid=985 ; code=(null) ; status=0/0 }
EnvironmentFiles=/etc/anvil/node-a.env (ignore_errors=no)
WorkingDirectory=/opt/anvil
RootDirectory=
RootImage=
ExtensionDirectories=
MountImages=
CapabilityBoundingSet=
AmbientCapabilities=
User=anvil
Group=anvil
DynamicUser=no
SupplementaryGroups=
ReadWritePaths=/var/lib/anvil
PrivateTmp=yes
ProtectHome=yes
ProtectSystem=strict
NoNewPrivileges=yes
StateDirectory=
BindPaths=
BindReadOnlyPaths=
TemporaryFileSystem=
LoadState=loaded
FragmentPath=/etc/systemd/system/anvil-a.service
DropInPaths=
UnitFileState=enabled
NeedDaemonReload=no
`

const systemd257MissingServiceShow = `WorkingDirectory=
RootDirectory=
RootImage=
ExtensionDirectories=
MountImages=
CapabilityBoundingSet=cap_chown cap_dac_override cap_dac_read_search cap_fowner cap_fsetid cap_kill cap_setgid cap_setuid cap_setpcap cap_linux_immutable cap_net_bind_service cap_net_broadcast cap_net_admin cap_net_raw cap_ipc_lock cap_ipc_owner cap_sys_module cap_sys_rawio cap_sys_chroot cap_sys_ptrace cap_sys_pacct cap_sys_admin cap_sys_boot cap_sys_nice cap_sys_resource cap_sys_time cap_sys_tty_config cap_mknod cap_lease cap_audit_write cap_audit_control cap_setfcap cap_mac_override cap_mac_admin cap_syslog cap_wake_alarm cap_block_suspend cap_audit_read cap_perfmon cap_bpf cap_checkpoint_restore
AmbientCapabilities=
User=
Group=
DynamicUser=no
SupplementaryGroups=
ReadWritePaths=
PrivateTmp=no
ProtectHome=no
ProtectSystem=no
NoNewPrivileges=no
StateDirectory=
BindPaths=
BindReadOnlyPaths=
TemporaryFileSystem=
LoadState=not-found
FragmentPath=
DropInPaths=
UnitFileState=
NeedDaemonReload=no
`

const systemd257MissingTimerShow = `Unit=
LoadState=not-found
FragmentPath=
DropInPaths=
UnitFileState=
NeedDaemonReload=no
`

const systemd257AutoServiceShow = `ExecStart={ path=/usr/local/bin/anvil ; argv[]=/usr/local/bin/anvil upgrade auto run --policy=desired ; ignore_errors=no ; start_time=[n/a] ; stop_time=[n/a] ; pid=0 ; code=(null) ; status=0/0 }
ExecStartEx={ path=/usr/local/bin/anvil ; argv[]=/usr/local/bin/anvil upgrade auto run --policy=desired ; flags= ; start_time=[n/a] ; stop_time=[n/a] ; pid=0 ; code=(null) ; status=0/0 }
WorkingDirectory=
RootDirectory=
RootImage=
ExtensionDirectories=
MountImages=
CapabilityBoundingSet=cap_chown cap_dac_override cap_dac_read_search cap_fowner cap_fsetid cap_kill cap_setgid cap_setuid cap_setpcap cap_linux_immutable cap_net_bind_service cap_net_broadcast cap_net_admin cap_net_raw cap_ipc_lock cap_ipc_owner cap_sys_module cap_sys_rawio cap_sys_chroot cap_sys_ptrace cap_sys_pacct cap_sys_admin cap_sys_boot cap_sys_nice cap_sys_resource cap_sys_time cap_sys_tty_config cap_mknod cap_lease cap_audit_write cap_audit_control cap_setfcap cap_mac_override cap_mac_admin cap_syslog cap_wake_alarm cap_block_suspend cap_audit_read cap_perfmon cap_bpf cap_checkpoint_restore
AmbientCapabilities=
User=
Group=
DynamicUser=no
SupplementaryGroups=
ReadWritePaths=
PrivateTmp=no
ProtectHome=no
ProtectSystem=no
NoNewPrivileges=no
StateDirectory=
BindPaths=
BindReadOnlyPaths=
TemporaryFileSystem=
LoadState=loaded
FragmentPath=/etc/systemd/system/anvil_upgrade.service
DropInPaths=
UnitFileState=static
NeedDaemonReload=no
`

const systemd257AutoTimerShow = `Unit=anvil_upgrade.service
TimersCalendar={ OnCalendar=*-*-* *:00:00 ; next_elapse=Thu 2026-12-03 14:00:00 UTC }
LoadState=loaded
FragmentPath=/etc/systemd/system/anvil_upgrade.timer
DropInPaths=
UnitFileState=enabled
NeedDaemonReload=no
`

func systemd257Reply(raw string) systemdShowRunner {
	return func(context.Context, ...string) ([]byte, error) { return []byte(raw), nil }
}

func TestSystemd257EffectiveUnitFixtures(t *testing.T) {
	node, err := queryEffectiveUnit("anvil-a.service", systemd257Reply(systemd257NodeShow))
	if err != nil {
		t.Fatal(err)
	}
	file, ok := parseNodeUnitFile("anvil-a", []byte(systemd257NodeUnit), func(string) (int, int, error) { return 1, 1, nil })
	if !ok || nodeValuesDiffer("/etc/systemd/system/anvil-a.service", file, node) != "" {
		t.Fatalf("node=%+v file=%+v", node, file)
	}

	deps, _, _ := automaticTestDeps(t)
	deps.unitInfo = func(name string) (effectiveUnit, error) {
		if name == autoServiceName {
			return queryEffectiveUnit(name, systemd257Reply(systemd257MissingServiceShow))
		}
		return queryEffectiveUnit(name, systemd257Reply(systemd257MissingTimerShow))
	}
	service, timer, err := inspectAutomaticUnits(deps)
	if err != nil || service.state != effectiveUnitMissing || timer.state != effectiveUnitMissing {
		t.Fatalf("service=%+v timer=%+v err=%v", service, timer, err)
	}

	loadedService, err := queryEffectiveUnit(autoServiceName, systemd257Reply(systemd257AutoServiceShow))
	if err != nil || schedulerValuesDiffer(autoServiceName, []byte(renderAutoService()), loadedService) != "" {
		t.Fatalf("service=%+v err=%v", loadedService, err)
	}
	loadedTimer, err := queryEffectiveUnit(autoTimerName, systemd257Reply(systemd257AutoTimerShow))
	if err != nil || schedulerValuesDiffer(autoTimerName, []byte(renderAutoTimer()), loadedTimer) != "" {
		t.Fatalf("timer=%+v err=%v", loadedTimer, err)
	}
}

func TestFakeSystemdOmitsEmptyRepeatableProperties(t *testing.T) {
	deps, _, _ := automaticTestDeps(t)
	fake := newFakeSystemd(deps.paths.systemdDir)
	raw, err := fake.show(context.Background(), effectiveUnitQueryArgs(autoTimerName)...)
	if err != nil || string(raw) != systemd257MissingTimerShow {
		t.Fatalf("show=%q err=%v", raw, err)
	}
	if _, err := fake.unitInfo(autoTimerName); err != nil {
		t.Fatal(err)
	}
}
