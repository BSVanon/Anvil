package main

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/BSVanon/Anvil/internal/netguard"
	"github.com/stretchr/testify/require"
)

func TestIdentityTLaunchOracle(t *testing.T) {
	f := newIdentityTResolveFixture(t, nil, 1)
	f.launch = &identityTLaunchChecks{}
	peers := newIdentityTResolvePeers(f)
	peers.fullRound()
	require.NoError(t, f.launch.noPeerRequests("RR9"))

	status, code, cache := http.StatusServiceUnavailable, "unavailable", "no-store"
	var foundBody []byte
	sendFound, askPeer := false, false
	lateCacheHeader := false
	f.n.handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if askPeer {
			req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, peers.urls[0]+"/lookup", nil)
			require.NoError(t, err)
			resp, err := netguard.PublicClient(netguard.Options{}).Do(req)
			require.NoError(t, err)
			require.Equal(t, []string{"false"}, resp.Header.Values("X-Overlay-Complete"))
			require.NoError(t, resp.Body.Close())
		}
		if sendFound {
			_, _ = w.Write(foundBody)
			return
		}
		if !lateCacheHeader && cache != "" {
			w.Header().Set("Cache-Control", cache)
		}
		w.WriteHeader(status)
		if lateCacheHeader {
			w.Header().Set("Cache-Control", cache)
		}
		_, _ = fmt.Fprintf(w, `{"metanetHandles":"1.0","error":{"code":%q,"message":"retry"}}`, code)
	})

	assertRule := func(t *testing.T, result error) {
		t.Helper()
		observed, err := faultClassify(result, []string{"RR9"})
		require.NoError(t, err)
		require.Contains(t, observed, "RR9")
	}
	for _, tc := range []struct {
		label       string
		status      int
		code, cache string
	}{
		{"negative miss", 404, "handle-not-found", "no-store"},
		{"negative revocation", 410, "handle-revoked", "no-store"},
		{"wrong error code", 503, "handle-not-found", "no-store"},
		{"missing cache directive", 503, "unavailable", ""},
	} {
		t.Run(tc.label, func(t *testing.T) {
			status, code, cache = tc.status, tc.code, tc.cache
			assertRule(t, f.wantLaunchUnavailable("RR9", tc.label, f.resolve(identityTTarget)))
		})
	}
	status, code, cache = http.StatusServiceUnavailable, "unavailable", "no-store"
	t.Run("late cache directive", func(t *testing.T) {
		lateCacheHeader = true
		t.Cleanup(func() { lateCacheHeader = false })
		assertRule(t, f.wantLaunchUnavailable("RR9", "late cache directive", f.resolve(identityTTarget)))
	})
	require.NoError(t, f.wantLaunchUnavailable("RR9", "valid miss", f.resolve(identityTTarget)))
	admitted := f.admit(1, identityTTarget, identityTDomain, false, false)
	foundBody = identityTHTTPFoundBody(t, f.query(identityTTarget), identityTAdmittedCertificate(t, admitted))
	assertRule(t, f.launchFound(identityTTarget, admitted, "RR9"))
	sendFound = true
	require.NoError(t, f.launchFound(identityTTarget, admitted, "RR9"))
	assertRule(t, f.wantLaunchUnavailable("RR9", "blanket Found", f.resolve(identityTTarget)))

	// A well-formed unavailable response cannot cover up a peer request.
	sendFound, askPeer = false, true
	require.NoError(t, f.wantLaunchUnavailable("RR9", "miss with peer request", f.resolve(identityTTarget)))
	assertRule(t, f.launch.noPeerRequests("RR9"))
}
