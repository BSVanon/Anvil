package main

import (
	"testing"

	"github.com/BSVanon/Anvil/internal/config/settings"
	"github.com/stretchr/testify/require"
)

func TestHandlesSettingsSurfaces(t *testing.T) {
	for _, tc := range []struct{ key, value, invalid, defaultValue string }{
		{"handles.manifest_cache_secs", "30", "29", "300"},
		{"handles.manifest_timeout_secs", "10", "11", "5"},
		{"handles.trust_pins", `["pin.example=0371f0ec5992a9d38e09fe528e367890969c66eaebdb01b4d35a2fc0d61251b3f9"]`, `["private-sentinel"]`, "[]"},
	} {
		t.Run(tc.key, func(t *testing.T) {
			require.Equal(t, settings.AppliesRestart, settings.Applies(tc.key))
			for _, set := range []func(*testing.T, string, string) error{setThroughConfigStore, setThroughInstall, setThroughAdminPatch} {
				require.NoError(t, set(t, tc.key, tc.value))
				err := set(t, tc.key, tc.invalid)
				require.ErrorContains(t, err, tc.key)
				require.NotContains(t, err.Error(), "private-sentinel")
			}
			store, _ := operationalStore(t)
			_, err := store.SetAssignment(tc.key+"="+tc.value, settings.OverlayLayer)
			require.NoError(t, err)
			_, err = store.Unset(tc.key, settings.OverlayLayer)
			require.NoError(t, err)
			require.NoError(t, operationalValueMatches(store, tc.key, tc.defaultValue))
		})
	}
}
