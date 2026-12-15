package doctor

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestContentIsolationResult(t *testing.T) {
	const host = "content.nodes.example"
	const identity = "02abcdef"
	good := func(_ context.Context, endpoint string) (string, error) {
		if !strings.HasPrefix(endpoint, "https://") || !strings.HasSuffix(endpoint, "."+host+"/.well-known/identity") {
			t.Fatalf("probe endpoint = %q", endpoint)
		}
		return identity, nil
	}
	for _, tc := range []struct {
		name   string
		inputs Inputs
		want   Status
		state  string
	}{
		{"off", Inputs{}, StatusSkipped, ""},
		{"matching identity", Inputs{ContentIsolatedHost: host, NodeIdentity: identity, IsolationProbe: good}, StatusOK, ContentIsolationStateConfirmed},
		{"wrong identity", Inputs{ContentIsolatedHost: host, NodeIdentity: identity, IsolationProbe: func(context.Context, string) (string, error) { return "other", nil }}, StatusWarn, ContentIsolationStateIdentityMismatch},
		{"redirect", Inputs{ContentIsolatedHost: host, NodeIdentity: identity, IsolationProbe: func(context.Context, string) (string, error) { return "", ErrContentIsolationRedirect }}, StatusWarn, ContentIsolationStateRedirect},
		{"priced or gated", Inputs{ContentIsolatedHost: host, NodeIdentity: identity, IsolationProbe: func(context.Context, string) (string, error) { return "", ErrContentIsolationAccessControlled }}, StatusWarn, ContentIsolationStateAccessControlled},
		{"failure", Inputs{ContentIsolatedHost: host, NodeIdentity: identity, IsolationProbe: func(context.Context, string) (string, error) { return "", errors.New("failed") }}, StatusWarn, ContentIsolationStateUnreachable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := ContentIsolationResult(context.Background(), tc.inputs)
			state, _ := got.Fields["state"].(string)
			if got.Status != tc.want || state != tc.state {
				t.Fatalf("result = %#v, want status %s state %q", got, tc.want, tc.state)
			}
		})
	}
}
