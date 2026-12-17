package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDoctorSkipsNonNodeRemediation(t *testing.T) {
	dir := t.TempDir()
	old := cliSystemdDir
	cliSystemdDir = dir
	t.Cleanup(func() { cliSystemdDir = old })
	if err := os.WriteFile(filepath.Join(dir, "anvil-cert.service"), []byte(legoUnit), 0644); err != nil {
		t.Fatal(err)
	}
	script := `#!/bin/sh
case "$1" in
	list-units) printf 'anvil-cert.service loaded %s start\n' "$CERT_STATE" ;;
	show)
		if [ "$2" = anvil-cert.service ]; then
			printf '%s\n' "$*" >> "$ACTIONS"
			printf 'ProtectSystem=strict\nPrivateTmp=no\n'
		else
			printf 'ActiveState=%s\nNRestarts=8\nFragmentPath=%s/anvil-cert.service\n' "$CERT_STATE" "$UNIT_DIR"
		fi
		;;
	*)
		printf '%s\n' "$*" >> "$ACTIONS"
		exit 1
		;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "systemctl"), []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("UNIT_DIR", dir)
	for _, state := range []string{"active", "activating"} {
		t.Run(state, func(t *testing.T) {
			t.Setenv("CERT_STATE", state)
			dataDir := t.TempDir()
			actions := filepath.Join(dataDir, "actions")
			t.Setenv("ACTIONS", actions)
			header := filepath.Join(dataDir, "headers", "old")
			if err := os.Mkdir(filepath.Dir(header), 0755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(header, nil, 0644); err != nil {
				t.Fatal(err)
			}

			output := captureStdout(t, func() {
				runSelfHealingChecksWithAPI(dataDir, "", false, true, false)
			})
			if strings.Contains(output, "anvil-cert") {
				t.Errorf("doctor reported a remediation for the certificate unit:\n%s", output)
			}
			services, err := systemdUpgradeServices(false, false)
			if err != nil || len(services) != 1 {
				t.Fatalf("unfiltered service list = %v, %v, want the certificate unit", services, err)
			}
			restarted, err := rebuildHeaderStore(dataDir, "http://127.0.0.1:1", services)
			if restarted || err != nil {
				t.Errorf("header rebuild restarted a service: restarted = %v, err = %v", restarted, err)
			}
			if _, err := os.Stat(header); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("header store was not wiped: %v", err)
			}
			if log, err := os.ReadFile(actions); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("doctor attempted remediation or a health check: log = %s, err = %v", log, err)
			}
		})
	}
}
