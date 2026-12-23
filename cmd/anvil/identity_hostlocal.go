package main

import (
	"errors"
	"reflect"

	"github.com/BSVanon/Anvil/internal/config/settings"
)

var errHostLocalEdit = errors.New("the setting cannot be edited in place")

// keepHostLocalSettings returns the bundled settings with this server's own
// values for the host-local keys (settings.HostLocalKeys): a key the deployed
// file sets keeps its deployed value, and a key only the bundle sets is
// dropped, so the new server's layout stands. It returns the keys whose value
// it changed. A key it cannot edit in place (a multi-line value, a dotted or
// inline form) keeps the bundle's value and is returned in unchanged, so the
// import never refuses a bundle that loaded before.
func keepHostLocalSettings(deployed, bundled []byte) (merged []byte, kept, unchanged []string, err error) {
	deployedValues, err := flattenedTOML(deployed)
	if err != nil {
		return nil, nil, nil, err
	}
	bundledValues, err := flattenedTOML(bundled)
	if err != nil {
		return nil, nil, nil, err
	}
	text := string(bundled)
	for _, key := range settings.HostLocalKeys() {
		have, hasDeployed := deployedValues[key]
		want, hasBundled := bundledValues[key]
		if hasDeployed == hasBundled && (!hasDeployed || reflect.DeepEqual(have, want)) {
			continue
		}
		candidate, editErr := editHostLocal(text, key, have, hasDeployed)
		if editErr == nil {
			if values, flatErr := flattenedTOML([]byte(candidate)); flatErr != nil || !sameHostLocal(values, key, have, hasDeployed) {
				editErr = flatErr
				if editErr == nil {
					editErr = errHostLocalEdit
				}
			}
		}
		if editErr != nil {
			unchanged = append(unchanged, key)
			continue
		}
		text = candidate
		kept = append(kept, key)
	}
	return []byte(text), kept, unchanged, nil
}

func sameHostLocal(values map[string]any, key string, want any, wanted bool) bool {
	got, present := values[key]
	return present == wanted && (!wanted || reflect.DeepEqual(got, want))
}

func editHostLocal(text, key string, value any, set bool) (string, error) {
	if !set {
		return settings.UnsetText(text, key)
	}
	literal, err := settings.TOMLLiteral(value)
	if err != nil {
		return "", err
	}
	return settings.ApplyText(text, settings.Assignment{Key: key, Value: value, Literal: literal})
}
