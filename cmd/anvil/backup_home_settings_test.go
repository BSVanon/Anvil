package main

import "testing"

// Both BH1 keys use every general settings path: config set, install --set,
// and the authenticated settings API.
func TestBackupHomeSettingsSurfaces(t *testing.T) {
	settings := []struct {
		key, value, below, above string
	}{
		{key: "messaging.backup_homes", value: "false"},
		{key: "messaging.backup_home_peers", value: "17", below: "0", above: "1025"},
		{key: "messaging.backup_home_new_owners_per_hour", value: "19", below: "0", above: "10001"},
	}
	for _, setting := range settings {
		for _, surface := range []struct {
			name string
			set  func(*testing.T, string, string) error
		}{
			{name: "config set", set: setThroughConfigStore},
			{name: "install --set", set: setThroughInstall},
			{name: "settings API", set: setThroughAdminPatch},
		} {
			t.Run(setting.key+"/"+surface.name, func(t *testing.T) {
				if err := surface.set(t, setting.key, setting.value); err != nil {
					t.Fatal(err)
				}
				for _, invalid := range []string{setting.below, setting.above} {
					if invalid == "" {
						continue
					}
					if err := surface.set(t, setting.key, invalid); err == nil {
						t.Fatalf("accepted %s=%s", setting.key, invalid)
					}
				}
			})
		}
	}
}
