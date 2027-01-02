package main

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestIdentityResolveC5RT17(t *testing.T) {
	factory := identityTInProcessResolve["RT-17"]
	require.NotNil(t, factory)
	f := newIdentityTResolveFixture(t, factory, 1)
	require.NoError(t, identityTFreshCallers(f))
}

// TestIdentityT exercises the registered subjects. Guard against an expected
// failure masking a missing resolver or a regression in one of those runs.
func TestIdentityResolveC15Registrations(t *testing.T) {
	for _, id := range []string{"RT-17", "RT-22", "RT-24", "RT-25"} {
		t.Run(id, func(t *testing.T) {
			subject, factory := identityTLaunchProcess, identityTLaunchInProcessResolve[id]
			if id == "RT-17" {
				subject, factory = "in-process", identityTInProcessResolve[id]
			}
			require.NotContains(t, identityTPending, faultPair{id, subject})
			require.NotNil(t, factory)
		})
	}
}
