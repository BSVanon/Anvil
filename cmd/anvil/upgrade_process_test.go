package main

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

const legoUnit = "[Service]\nType=oneshot\nExecStart=/usr/bin/lego renew\n"

func TestUpgradeRestartDiscoverySkipsNonNodeUnits(t *testing.T) {
	dir := t.TempDir()
	writeCLINetworkUnit(t, dir, "anvil-a", "")
	old := cliSystemdDir
	cliSystemdDir = dir
	t.Cleanup(func() { cliSystemdDir = old })
	for _, name := range []string{"anvil-label-cert", "anvil-b"} {
		if err := os.WriteFile(filepath.Join(dir, name+".service"), []byte(legoUnit), 0644); err != nil {
			t.Fatal(err)
		}
	}
	script := `#!/bin/sh
case "$1" in
	list-units)
		[ "$LIST_FAILS" != yes ] || exit 1
		printf '%s\n' 'anvil-a.service loaded active running' "anvil-label-cert.service loaded $CERT_STATE start"
		if [ -n "$STALE_STATE" ]; then
			printf '%s\n' "anvil-empty.service not-found $STALE_STATE dead" "anvil-deleted.service not-found $STALE_STATE dead"
		fi
		;;
	show)
		fragment="$UNIT_DIR/$3"
		case "$3" in
			anvil-a.service) state=active ;;
			anvil-label-cert.service) state=$CERT_STATE ;;
		anvil-empty.service) state=$STALE_STATE; fragment= ;;
		anvil-deleted.service) state=$STALE_STATE ;;
			*) exit 1 ;;
		esac
		printf 'ActiveState=%s\nFragmentPath=%s\n' "$state" "$fragment"
		;;
	is-active)
		printf 'active\n'
		;;
	*) exit 1 ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "systemctl"), []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("UNIT_DIR", dir)
	t.Setenv("LIST_FAILS", "no")
	t.Setenv("STALE_STATE", "")
	want := []string{"anvil-a"}
	for _, state := range []string{"active", "activating"} {
		t.Run(state, func(t *testing.T) {
			t.Setenv("CERT_STATE", state)
			if got := runningAnvilServices(); !slices.Equal(got, want) {
				t.Errorf("manual restart services = %v, want %v", got, want)
			}
			got, err := strictRunningAnvilServices()
			if err != nil || !slices.Equal(got, want) {
				t.Fatalf("automatic restart services = %v, %v, want %v", got, err, want)
			}
			unfiltered, err := systemdUpgradeServices(false, false)
			if err != nil || len(unfiltered) != 2 || unfiltered[1].Name != "anvil-label-cert" {
				t.Fatalf("orphan scan's service list = %v, %v, want both units", unfiltered, err)
			}
		})
	}

	t.Run("stale fragments", func(t *testing.T) {
		t.Setenv("CERT_STATE", "activating")
		t.Setenv("STALE_STATE", "inactive")
		states, err := enumerateUpgradeServices(true)
		if err != nil || len(states) != 3 || states[1].Name != "anvil-empty" || states[2].Name != "anvil-deleted" {
			t.Fatalf("strict enumeration = %v, %v, want both stale units listed", states, err)
		}
		if err := automaticUpgradePreflight(dir, strictRunningAnvilServices); err != nil {
			t.Fatalf("inactive stale units blocked strict preflight: %v", err)
		}

		t.Setenv("STALE_STATE", "activating")
		want := []string{"anvil-a", "anvil-empty", "anvil-deleted"}
		got, err := strictRunningAnvilServices()
		if err != nil || !slices.Equal(got, want) {
			t.Fatalf("automatic restart services = %v, %v, want %v", got, err, want)
		}
		if got := runningAnvilServices(); !slices.Equal(got, want) {
			t.Fatalf("manual restart services = %v, want %v", got, want)
		}
	})

	t.Run("legacy fallback", func(t *testing.T) {
		t.Setenv("LIST_FAILS", "yes")
		if got := runningAnvilServices(); !slices.Equal(got, want) {
			t.Fatalf("manual restart services = %v, want %v", got, want)
		}
		path := filepath.Join(dir, "anvil-b.service")
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		want := []string{"anvil-a", "anvil-b"}
		if got := runningAnvilServices(); !slices.Equal(got, want) {
			t.Fatalf("manual restart services = %v, want %v with missing fragment", got, want)
		}
	})

	t.Run("drop-ins change executable", func(t *testing.T) {
		t.Setenv("CERT_STATE", "activating")
		configPath := filepath.Join(dir, "anvil-a.toml")
		writeDropIn(t, dir, "anvil-label-cert.service.d", "20-start.conf", fmt.Sprintf("[Service]\nExecStart=/opt/anvil/anvil -config %s\n", configPath))
		writeDropIn(t, dir, "anvil-label-cert.service.d", "10-reset.conf", "[Service]\nExecStart =\n")
		writeDropIn(t, dir, "anvil-a.service.d", "20-cert.conf", "[Service]\nExecStart=\nExecStart=/usr/bin/lego renew\n")

		paths, err := strictServiceConfigs(dir, []string{"anvil-a", "anvil-label-cert"})
		if err != nil || len(paths) != 1 || paths["anvil-label-cert"] != configPath {
			t.Fatalf("CLI discovered paths = %v, %v, want only %s for the overridden node", paths, err, configPath)
		}
		want := []string{"anvil-label-cert"}
		got, err := strictRunningAnvilServices()
		if err != nil || !slices.Equal(got, want) {
			t.Fatalf("automatic restart services = %v, %v, want %v", got, err, want)
		}
		if got := runningAnvilServices(); !slices.Equal(got, want) {
			t.Fatalf("manual restart services = %v, want %v", got, want)
		}
		if err := automaticUpgradePreflight(dir, strictRunningAnvilServices); err != nil {
			t.Fatalf("preflight could not use config from effective ExecStart: %v", err)
		}
	})
}
