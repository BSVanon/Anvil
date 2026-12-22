package settings

import (
	"reflect"
	"sort"
)

// RestartSnapshot holds the effective restart-applied values from one boot.
// The values stay internal so the comparison can include secrets.
type RestartSnapshot struct {
	values map[string]any
}

// CaptureRestartValues copies the TOML values out of the boot configuration.
func CaptureRestartValues(effective any) RestartSnapshot {
	snapshot := RestartSnapshot{values: make(map[string]any)}
	for _, key := range KnownKeys(effective) {
		if Applies(key.Name) == AppliesRestart {
			snapshot.values[key.Name] = restartValue(effective, key.Name)
		}
	}
	return snapshot
}

// ChangedKeys returns the sorted names of settings that differ from boot.
func (boot RestartSnapshot) ChangedKeys(effective any) []string {
	var keys []string
	for key, value := range boot.values {
		if !reflect.DeepEqual(value, restartValue(effective, key)) {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	return keys
}

func restartValue(effective any, key string) any {
	value, _ := reflectedValue(effective, key) // An absent optional section has no value.
	return settingValue(value, key, false)
}
