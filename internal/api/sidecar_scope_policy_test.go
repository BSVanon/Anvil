package api

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/BSVanon/Anvil/internal/capbox"
	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/BSVanon/Anvil/internal/ohttpgateway"
	"github.com/BSVanon/Anvil/internal/sidecar"
	authhttp "github.com/bsv-blockchain/go-sdk/auth/clients/authhttp"
)

var testSidecarScopes = []string{sidecar.ScopePublish, sidecar.ScopeOverlaySubmit, sidecar.ScopeBroadcast,
	sidecar.ScopePrivateRead, sidecar.ScopeAdminRead, sidecar.ScopeAdminWrite, sidecar.ScopeWatch}

func requireScopedDenial(t *testing.T, reply scopedReply) {
	t.Helper()
	require.Equal(t, http.StatusUnauthorized, reply.status, reply.body)
	require.Equal(t, "{\"code\":\"ERR_SIDECAR_AUTH\",\"status\":\"error\"}\n", reply.body)
}

func TestScopedPaymentRecoveryOperatorOnlyForAllScopeCombinations(t *testing.T) {
	srv, store, dir := brc105AdminFixture(t)
	t.Cleanup(srv.Close)
	record := brc105AdminSave(t, store, strings.Repeat("ab", 32))
	store.release(record)
	target := "/admin/brc105/recovery/" + strings.TrimSuffix(record, ".json")
	require.Equal(t, http.StatusOK, tokenAdminRequest(srv, "GET", "/admin/brc105/recovery", "test-token", "").Code)
	f := newScopedFixture(t, srv, 0)
	f.add(t, "anchor", []string{sidecar.ScopePublish}, nil)
	caller := f.add(t, "caller", nil, nil)
	for mask := range 1 << len(testSidecarScopes) {
		caller.entry.Scopes = nil
		for i, scope := range testSidecarScopes {
			if mask&(1<<i) != 0 {
				caller.entry.Scopes = append(caller.entry.Scopes, scope)
			}
		}
		require.NoError(t, f.Set(caller.entry))
		requireScopedDenial(t, f.call(t, caller, "GET", "/admin/brc105/recovery", nil))
		requireScopedDenial(t, f.call(t, caller, "DELETE", target, nil))
	}
	require.FileExists(t, filepath.Join(dir, record))
}

func TestScopedStorageUnblockOperatorOnlyForAllScopeCombinations(t *testing.T) {
	srv := NewServer(ServerConfig{AuthToken: "token"})
	t.Cleanup(srv.Close)
	store, _ := newStorageTestStore(t, nil)
	srv.SetStorage(store, store.Options())
	hash := strings.Repeat("ab", 32)
	require.NoError(t, store.BlockHash(hash))
	path := "/admin/storage/blocklist/" + hash
	f := newScopedFixture(t, srv, 0)
	f.add(t, "anchor", []string{sidecar.ScopePublish}, nil)
	caller := f.add(t, "caller", nil, nil)
	for mask := range 1 << len(testSidecarScopes) {
		caller.entry.Scopes = nil
		for i, scope := range testSidecarScopes {
			if mask&(1<<i) != 0 {
				caller.entry.Scopes = append(caller.entry.Scopes, scope)
			}
		}
		require.NoError(t, f.Set(caller.entry))
		requireScopedDenial(t, f.call(t, caller, "DELETE", path, nil))
	}
	require.True(t, store.IsHashBlocked(hash))
	require.Equal(t, http.StatusOK, tokenAdminRequest(srv, "DELETE", path, "token", "").Code)
	require.False(t, store.IsHashBlocked(hash))
}

func TestScopedPeerRemovalPreservesEffectiveMeshClosure(t *testing.T) {
	peer := "02" + strings.Repeat("11", 32)
	path := "/admin/peers/" + peer
	const bodyPath = "/admin/peers"
	body := []byte(`{"pubkey":"` + peer + `"}`)
	for _, closed := range []bool{false, true} {
		name, setting := "implicit", "closed = false"
		if closed {
			name, setting = "explicit", "closed = true"
		}
		t.Run(name, func(t *testing.T) {
			store, _, _ := newAdminSettingsStore(t, nil, "", `[mesh]`+"\n"+setting+`
allowed_peers = ["`+peer+`"]
seeds = ["wss://peer.invalid/mesh"]
[overlay]
named_peers = ["https://peer.invalid"]
[bsv]
header_fallback_peers = ["https://peer.invalid"]
`)
			before, err := config.ReadPeerRoster(store)
			require.NoError(t, err)
			_, identity, node := newKeyWallet(t)
			_, operatorKey, operator := newKeyWallet(t)
			srv := NewServer(ServerConfig{AuthToken: "token", Wallet: node, IdentityPub: identity,
				Admin: AdminConfig{Settings: store, OperatorKeys: []string{operatorKey}}})
			t.Cleanup(srv.Close)
			f := newScopedFixture(t, srv, 0)
			caller := f.add(t, "editor", []string{sidecar.ScopeAdminWrite}, nil)
			if closed {
				reply := f.call(t, caller, http.MethodDelete, path, nil)
				require.Equal(t, http.StatusOK, reply.status, reply.body)
			} else {
				for _, target := range []string{path, bodyPath} {
					payload := body
					if target == path {
						payload = nil
					}
					reply := f.call(t, caller, http.MethodDelete, target, payload)
					require.Equal(t, http.StatusBadRequest, reply.status, reply.body)
					after, err := config.ReadPeerRoster(store)
					require.NoError(t, err)
					require.Equal(t, before, after)
				}
				require.Equal(t, http.StatusOK, tokenAdminRequest(srv, http.MethodDelete, path, "token", "").Code)
				add := `{"pubkey":"` + peer + `","mesh_url":"wss://peer.invalid/mesh","overlay_url":"https://peer.invalid"}`
				require.Equal(t, http.StatusOK, tokenAdminRequest(srv, http.MethodPost, bodyPath, "token", add).Code)
				server := httptest.NewServer(srv.Handler())
				t.Cleanup(server.Close)
				res, err := authhttp.New(operator).Fetch(t.Context(), server.URL+path,
					&authhttp.SimplifiedFetchRequestOptions{Method: http.MethodDelete})
				require.NoError(t, err)
				defer res.Body.Close()
				response, err := io.ReadAll(res.Body)
				require.NoError(t, err)
				require.Equal(t, http.StatusOK, res.StatusCode, string(response))
			}
			after, err := config.ReadPeerRoster(store)
			require.NoError(t, err)
			require.Empty(t, after.AllowedPeers)
		})
	}
}

func TestScopedQueuesAndOHTTPAdministrationOperatorOnly(t *testing.T) {
	q := newQueueRig(t, capbox.Options{}, nil)
	_, _, owner := newKeyWallet(t)
	id, _ := q.create(t, owner, nil)
	original := q.admin(t, "GET", "/admin/boxes", "")
	require.Equal(t, http.StatusOK, original.code)
	require.Contains(t, string(original.body), id)
	gateway := installTestOHTTP(t, q.srv, ohttpgateway.Options{}, 0, 0)
	initialKey := gateway.Status()
	f := newScopedFixture(t, q.srv, 0)
	caller := f.add(t, "all", testSidecarScopes, nil)
	requireScopedDenial(t, f.call(t, caller, "GET", "/admin/boxes", nil))
	for _, action := range []string{"suspend", "resume"} {
		requireScopedDenial(t, f.call(t, caller, "POST", "/admin/boxes/"+action, []byte(`{"box":"`+id+`"}`)))
	}
	requireScopedDenial(t, f.call(t, caller, "POST", "/admin/ohttp/rotate", nil))
	require.Equal(t, initialKey, gateway.Status())
	require.Equal(t, original.body, q.admin(t, "GET", "/admin/boxes", "").body)
}

var staleLagSeconds = regexp.MustCompile(`sync lag \d+s`)

func TestScopedPrivateStatsOnlyAddsPrivateEnvelopes(t *testing.T) {
	srv, _, _ := brc105AdminFixture(t)
	t.Cleanup(srv.Close)
	srv.SetChannels(newChannelPaidFixture(t).service)
	key, _, _ := newKeyWallet(t)
	for _, private := range []bool{false, true} {
		topic := "sample:public"
		if private {
			topic = "sample:private"
		}
		env := &envelope.Envelope{Type: "data", Topic: topic, Payload: `{"value":1}`, TTL: 60, Private: private, Timestamp: time.Now().Unix()}
		env.Sign(key)
		require.NoError(t, srv.envelopeStore.Ingest(env))
	}
	// The header block reports how long ago the tip header was mined, in whole
	// seconds read from the wall clock at each request. Three requests that
	// straddle a second boundary then differ in that one number, and in the
	// stale-headers warning that quotes it, whatever envelopes they may see.
	// Take the number out of both; the rest of the comparison is unchanged.
	decode := func(raw string) map[string]any {
		t.Helper()
		var result map[string]any
		require.NoError(t, json.Unmarshal([]byte(raw), &result))
		if headerInfo, ok := result["headers"].(map[string]any); ok {
			delete(headerInfo, "sync_lag_secs")
		}
		if warnings, ok := result["warnings"].([]any); ok {
			for i, warning := range warnings {
				if text, ok := warning.(string); ok {
					warnings[i] = staleLagSeconds.ReplaceAllString(text, "sync lag Ns")
				}
			}
		}
		return result
	}
	public := httptest.NewRecorder()
	srv.Handler().ServeHTTP(public, httptest.NewRequest("GET", "/stats", nil))
	require.Equal(t, http.StatusOK, public.Code)
	operator := tokenAdminRequest(srv, "GET", "/stats", "test-token", "")
	require.Equal(t, http.StatusOK, operator.Code)
	publicStats, operatorStats := decode(public.Body.String()), decode(operator.Body.String())
	require.NotEqual(t, publicStats["envelopes"], operatorStats["envelopes"])
	for _, name := range []string{"channels", "brc105", "brc121"} {
		require.Contains(t, operatorStats, name)
		require.NotContains(t, publicStats, name)
	}
	publicStats["envelopes"] = operatorStats["envelopes"]

	f := newScopedFixture(t, srv, 0)
	caller := f.add(t, "reader", []string{sidecar.ScopePrivateRead}, nil)
	scoped := f.call(t, caller, "GET", "/stats", nil)
	require.Equal(t, http.StatusOK, scoped.status)
	require.Equal(t, publicStats, decode(scoped.body))
}
