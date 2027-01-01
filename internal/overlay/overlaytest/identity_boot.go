package overlaytest

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

// BootIdentityLookup runs the daemon's identity boot passes before serving.
func BootIdentityLookup(t *testing.T, service interface {
	RunIdentityEvidencePass(context.Context) error
	RunIdentitySweeps(context.Context)
	RunIdentityConversion(context.Context) error
}) {
	t.Helper()
	require.NoError(t, service.RunIdentityEvidencePass(t.Context()))
	service.RunIdentitySweeps(t.Context())
	require.NoError(t, service.RunIdentityConversion(t.Context()))
}
