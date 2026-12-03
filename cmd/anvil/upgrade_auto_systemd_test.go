package main

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestEffectiveUnitQueryUsesFixedBoundedRequest(t *testing.T) {
	var gotArgs []string
	runner := func(ctx context.Context, args ...string) ([]byte, error) {
		deadline, ok := ctx.Deadline()
		if !ok || time.Until(deadline) > effectiveUnitQueryTimeout {
			t.Fatal("systemd query has no fixed deadline")
		}
		gotArgs = append([]string(nil), args...)
		return []byte("FragmentPath=/etc/systemd/system/anvil-a.service\n" +
			"DropInPaths=\nUser=daemon\nReadWritePaths=/data\nNeedDaemonReload=no\n" +
			"UnitFileState=enabled\nLoadState=loaded\nGroup=\nDynamicUser=no\nSupplementaryGroups=\n" +
			"WorkingDirectory=/opt/anvil\nProtectSystem=strict\nProtectHome=yes\nNoNewPrivileges=yes\nPrivateTmp=yes\n" +
			"AmbientCapabilities=\nCapabilityBoundingSet=\nExecStart=\nExecStartEx=\nExecStartPre=\nExecStartPost=\n" +
			"EnvironmentFiles=\nStateDirectory=\nExtensionDirectories=\nBindPaths=\nBindReadOnlyPaths=\nRootDirectory=\nRootImage=\n" +
			"TemporaryFileSystem=\nMountImages=\n"), nil
	}
	info, err := queryEffectiveUnit("anvil-a.service", runner)
	if err != nil || info.FragmentPath != "/etc/systemd/system/anvil-a.service" || info.User != "daemon" || info.ReadWritePaths != "/data" {
		t.Fatalf("info=%+v err=%v", info, err)
	}
	wantArgs := []string{"show", "anvil-a.service", "--no-pager", "--all"}
	for _, property := range effectiveServiceProperties {
		wantArgs = append(wantArgs, "--property="+property)
	}
	if !reflect.DeepEqual(gotArgs, wantArgs) {
		t.Fatalf("args=%v want=%v", gotArgs, wantArgs)
	}
	// systemctl prints nothing for a property a unit type lacks, so a timer
	// is asked only for the properties every unit has.
	timerReply := func(_ context.Context, args ...string) ([]byte, error) {
		gotArgs = append([]string(nil), args...)
		return []byte("LoadState=loaded\nFragmentPath=/etc/systemd/system/anvil_upgrade.timer\n" +
			"DropInPaths=\nNeedDaemonReload=no\nUnitFileState=enabled\nUnit=anvil_upgrade.service\n" +
			"TimersCalendar=\nTimersMonotonic=\n"), nil
	}
	if info, err := queryEffectiveUnit("anvil_upgrade.timer", timerReply); err != nil || info.UnitFileState != "enabled" {
		t.Fatalf("timer info=%+v err=%v", info, err)
	}
	for _, arg := range gotArgs {
		if arg == "--property=User" || arg == "--property=ReadWritePaths" {
			t.Fatalf("timer query asked for %s", arg)
		}
	}
	tooLarge := func(context.Context, ...string) ([]byte, error) {
		return []byte(strings.Repeat("x", maxEffectiveUnitOutput+1)), nil
	}
	if _, err := queryEffectiveUnit("anvil-a.service", tooLarge); err == nil {
		t.Fatal("oversized systemd output accepted")
	}
}

// The replies below are the shapes systemd 257 printed for these requests:
// properties come back in its own order, a repeatable property prints one
// line per entry, and a timer prints nothing for service properties.
func TestEffectiveUnitParsesObservedSystemdOutput(t *testing.T) {
	reply := func(text string) systemdShowRunner {
		return func(context.Context, ...string) ([]byte, error) { return []byte(text), nil }
	}
	timer := "Unit=anvil_upgrade.service\n" +
		"TimersCalendar={ OnCalendar=*-*-* *:00:00 ; next_elapse=(null) }\n" +
		"TimersMonotonic=\n" +
		"LoadState=loaded\nFragmentPath=/etc/systemd/system/anvil_upgrade.timer\nDropInPaths=\n" +
		"UnitFileState=enabled\nNeedDaemonReload=no\n"
	info, err := queryEffectiveUnit(autoTimerName, reply(timer))
	if err != nil || schedulerValuesDiffer(autoTimerName, []byte(renderAutoTimer()), info) != "" {
		t.Fatalf("hourly timer info=%+v err=%v", info, err)
	}
	daily := strings.Replace(timer, "*-*-* *:00:00 ; next_elapse=(null)", "*-*-* 00:00:00 ; next_elapse=Tue 2026-12-01 00:00:00 CST", 1)
	if info, err := queryEffectiveUnit(autoTimerName, reply(daily)); err != nil || schedulerValuesDiffer(autoTimerName, []byte(renderAutoTimer()), info) != "TimersCalendar" {
		t.Fatalf("daily timer info=%+v err=%v", info, err)
	}
	monotonic := timer + "TimersMonotonic={ OnUnitActiveUSec=1d ; next_elapse=2d 15min 44.325091s }\n" +
		"TimersMonotonic={ OnBootUSec=15min ; next_elapse=15min }\n"
	if info, err := queryEffectiveUnit(autoTimerName, reply(monotonic)); err != nil || len(info.TimersMonotonic) != 2 ||
		schedulerValuesDiffer(autoTimerName, []byte(renderAutoTimer()), info) != "TimersMonotonic" {
		t.Fatalf("monotonic timer info=%+v err=%v", info, err)
	}
	service := "User=\nGroup=\nDynamicUser=no\nSupplementaryGroups=\nWorkingDirectory=\n" +
		"ProtectSystem=no\nProtectHome=no\nNoNewPrivileges=no\nPrivateTmp=no\nAmbientCapabilities=\nCapabilityBoundingSet=cap_chown cap_dac_override cap_dac_read_search cap_fowner cap_fsetid cap_kill cap_setgid cap_setuid cap_setpcap cap_linux_immutable cap_net_bind_service cap_net_broadcast cap_net_admin cap_net_raw cap_ipc_lock cap_ipc_owner cap_sys_module cap_sys_rawio cap_sys_chroot cap_sys_ptrace cap_sys_pacct cap_sys_admin cap_sys_boot cap_sys_nice cap_sys_resource cap_sys_time cap_sys_tty_config cap_mknod cap_lease cap_audit_write cap_audit_control cap_setfcap cap_mac_override cap_mac_admin cap_syslog cap_wake_alarm cap_block_suspend cap_audit_read cap_perfmon cap_bpf cap_checkpoint_restore\n" +
		"ReadWritePaths=\nStateDirectory=\nExtensionDirectories=\nBindPaths=\nBindReadOnlyPaths=\nRootDirectory=\nRootImage=\nTemporaryFileSystem=\nMountImages=\n" +
		"LoadState=loaded\nFragmentPath=/etc/systemd/system/anvil_upgrade.service\n" +
		"ExecStart={ path=/usr/local/bin/anvil ; argv[]=/usr/local/bin/anvil upgrade auto run --policy=desired ; ignore_errors=no ; start_time=[Mon 2026-11-30 10:39:01 CST] ; stop_time=[n/a] ; pid=1315 ; code=(null) ; status=0/0 }\n" +
		"ExecStartEx={ path=/usr/local/bin/anvil ; argv[]=/usr/local/bin/anvil upgrade auto run --policy=desired ; flags= ; start_time=[Mon 2026-11-30 10:39:01 CST] ; stop_time=[n/a] ; pid=1315 ; code=(null) ; status=0/0 }\n" +
		"ExecStartPre=\nExecStartPost=\nEnvironmentFiles=\n" +
		"DropInPaths=\nUnitFileState=static\nNeedDaemonReload=no\n"
	info, err = queryEffectiveUnit(autoServiceName, reply(service))
	if err != nil || schedulerValuesDiffer(autoServiceName, []byte(renderAutoService()), info) != "" {
		t.Fatalf("service info=%+v err=%v", info, err)
	}
	privileged := strings.Replace(service, "flags= ;", "flags=privileged ;", 1)
	if info, err := queryEffectiveUnit(autoServiceName, reply(privileged)); err != nil || schedulerValuesDiffer(autoServiceName, []byte(renderAutoService()), info) != "ExecStart" {
		t.Fatalf("privileged service info=%+v err=%v", info, err)
	}
	notFound := "Unit=\nLoadState=not-found\nFragmentPath=\nDropInPaths=\nUnitFileState=\nNeedDaemonReload=no\n" +
		"TimersCalendar=\nTimersMonotonic=\n"
	if info, err := queryEffectiveUnit(autoTimerName, reply(notFound)); err != nil || info.LoadState != "not-found" {
		t.Fatalf("not-found timer info=%+v err=%v", info, err)
	}
	if _, err := queryEffectiveUnit(autoTimerName, reply(timer+"LoadState=loaded\n")); err == nil {
		t.Fatal("a repeated single-valued property was accepted")
	}
}
