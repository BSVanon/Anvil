package config

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

const goodHandlePinCertifierHex = "0371f0ec5992a9d38e09fe528e367890969c66eaebdb01b4d35a2fc0d61251b3f9"

func TestHandlesConfig(t *testing.T) {
	cfg, err := Parse(nil)
	require.NoError(t, err)
	require.Equal(t, 300, cfg.Handles.ManifestCacheSecs)
	require.Equal(t, 5, cfg.Handles.ManifestTimeoutSecs)
	require.Empty(t, cfg.Handles.TrustPins)

	var pins []string
	for i := range 256 {
		pins = append(pins, fmt.Sprintf("%q", fmt.Sprintf("pin%d.example=%s", i, goodHandlePinCertifierHex)))
	}
	for _, tc := range []struct {
		name, assignment string
		valid            bool
	}{
		{"cache low", "manifest_cache_secs=30", true},
		{"cache high", "manifest_cache_secs=3600", true},
		{"cache under", "manifest_cache_secs=29", false},
		{"cache over", "manifest_cache_secs=3601", false},
		{"timeout low", "manifest_timeout_secs=1", true},
		{"timeout high", "manifest_timeout_secs=10", true},
		{"timeout zero", "manifest_timeout_secs=0", false},
		{"timeout over", "manifest_timeout_secs=11", false},
		{"pins empty", "trust_pins=[]", true},
		{"pin valid", `trust_pins=["PIN.example=` + strings.ToUpper(goodHandlePinCertifierHex) + `"]`, true},
		{"pin maximum", "trust_pins=[" + strings.Join(pins, ",") + "]", true},
		{"pin overflow", "trust_pins=[" + strings.Join(pins, ",") + `,"other.example=` + goodHandlePinCertifierHex + `"]`, false},
		{"pin duplicate", `trust_pins=["pin.example=` + goodHandlePinCertifierHex + `","PIN.example=` + goodHandlePinCertifierHex + `"]`, false},
		{"pin shape", `trust_pins=["private-sentinel"]`, false},
		{"pin type", `trust_pins="private-sentinel"`, false},
		{"pin domain", `trust_pins=["private-sentinel=` + goodHandlePinCertifierHex + `"]`, false},
		{"pin key", `trust_pins=["private-sentinel.example=02` + strings.Repeat("f", 64) + `"]`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse([]byte("[handles]\n" + tc.assignment + "\n"))
			if tc.valid {
				require.NoError(t, err)
			} else {
				key, _, _ := strings.Cut(tc.assignment, "=")
				require.ErrorContains(t, err, "handles."+key)
				require.NotContains(t, err.Error(), "private-sentinel")
			}
		})
	}
}
