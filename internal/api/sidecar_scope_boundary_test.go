package api

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/stretchr/testify/require"

	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/BSVanon/Anvil/internal/gossip"
	"github.com/BSVanon/Anvil/internal/sidecar"
)

func TestScopedSidecarPublicLoopbackHeaders(t *testing.T) {
	srv := testServerWithPaymentGate(t, 100)
	t.Cleanup(srv.Close)
	f := newScopedFixture(t, srv, 0)
	all := f.add(t, "all", []string{sidecar.ScopePublish, sidecar.ScopeBroadcast, sidecar.ScopeAdminRead, sidecar.ScopePrivateRead}, nil)
	for _, pattern := range []string{"POST /data", "POST /broadcast", "GET /data", "GET /admin/ohttp", "POST /sendMessage"} {
		method, path := sampleSidecarRoute(pattern)
		public := func(spoof bool) *httptest.ResponseRecorder {
			r := httptest.NewRequest(method, path, nil)
			r.RemoteAddr = "127.0.0.1:5555"
			if spoof {
				f.sign(r, all, nil, time.Now())
				for _, name := range []string{"X-Anvil-Authed", "X-Anvil-Sidecar", "X-Anvil-Sidecar-Call",
					"X-Anvil-Sidecar-Scope", "X-Anvil-Sidecar-Scopes", "X-Sidecar-Name", "X-Sidecar-Scope",
					"Sidecar-Call", "Sidecar-Name", "Sidecar-Scope", "sidecarCallKey", "scopedCallScope"} {
					r.Header.Set(name, "all admin_read publish broadcast private_read")
					r.Header[strings.ToLower(name)] = []string{"admin_write"}
				}
			}
			w := httptest.NewRecorder()
			srv.Handler().ServeHTTP(w, r)
			return w
		}
		clean, spoofed := public(false), public(true)
		require.Equal(t, clean.Code, spoofed.Code, pattern)
		require.Equal(t, clean.Body.String(), spoofed.Body.String(), pattern)
		require.Equal(t, clean.Header(), spoofed.Header(), pattern)
	}
}

func TestScopedSidecarOperatorAndBRC31AuthResponses(t *testing.T) {
	_, node, nodeWallet := newKeyWallet(t)
	_, operator, operatorWallet := newKeyWallet(t)
	_, _, otherWallet := newKeyWallet(t)
	srv := NewServer(ServerConfig{Wallet: nodeWallet, IdentityPub: node, AuthToken: "operator-token",
		Admin: AdminConfig{OperatorKeys: []string{operator}}})
	t.Cleanup(srv.Close)
	f := newScopedFixture(t, srv, 0)
	public := httptest.NewServer(srv.Handler())
	t.Cleanup(public.Close)

	const path = "/admin/ohttp"
	tokenCases := []struct {
		header, value string
		status        int
	}{
		{"", "", http.StatusUnauthorized},
		{"X-Anvil-Auth", "wrong", http.StatusUnauthorized},
		{"X-Anvil-Auth", "operator-token", http.StatusOK},
		{"Authorization", "Bearer operator-token", http.StatusOK},
	}
	record := func(i int) *httptest.ResponseRecorder {
		r := httptest.NewRequest("GET", path, nil)
		if c := tokenCases[i]; c.header != "" {
			r.Header.Set(c.header, c.value)
		}
		w := httptest.NewRecorder()
		srv.Handler().ServeHTTP(w, r)
		return w
	}
	var before []*httptest.ResponseRecorder
	for i, test := range tokenCases {
		w := record(i)
		require.Equal(t, test.status, w.Code)
		before = append(before, w)
	}
	authorized, authorizedBody := adminAuthFetch(t, operatorWallet, public.URL+path)
	denied, deniedBody := adminAuthFetch(t, otherWallet, public.URL+path)
	require.Equal(t, http.StatusOK, authorized.StatusCode)
	require.Equal(t, http.StatusForbidden, denied.StatusCode)

	operatorSidecar := f.add(t, "operator-sidecar", []string{sidecar.ScopeAdminRead, sidecar.ScopeAdminWrite}, nil)
	require.Equal(t, authorizedBody, f.call(t, operatorSidecar, "GET", path, nil).body)
	rotate := f.call(t, operatorSidecar, "POST", "/admin/ohttp/rotate", nil)
	require.Equal(t, http.StatusUnauthorized, rotate.status)
	require.Contains(t, rotate.body, "ERR_SIDECAR_AUTH")
	for i, expected := range before {
		got := record(i)
		require.Equal(t, expected.Code, got.Code)
		require.Equal(t, expected.Body.String(), got.Body.String())
		require.Equal(t, expected.Header(), got.Header())
	}
	afterAuthorized, afterAuthorizedBody := adminAuthFetch(t, operatorWallet, public.URL+path)
	afterDenied, afterDeniedBody := adminAuthFetch(t, otherWallet, public.URL+path)
	require.Equal(t, authorized.StatusCode, afterAuthorized.StatusCode)
	require.Equal(t, authorizedBody, afterAuthorizedBody)
	require.Equal(t, denied.StatusCode, afterDenied.StatusCode)
	require.Equal(t, deniedBody, afterDeniedBody)
}

type peerInterestLog chan struct{}

func (l peerInterestLog) Write(p []byte) (int, error) {
	if strings.Contains(string(p), "peer interests updated") {
		select {
		case l <- struct{}{}:
		default:
		}
	}
	return len(p), nil
}

func TestScopedSidecarPublishKeepsClosedEnvelopeOffPublicClass(t *testing.T) {
	nodeKey, _, nodeWallet := newKeyWallet(t)
	memberKey, memberID, memberWallet := newKeyWallet(t)
	publicKey, publicID, publicWallet := newKeyWallet(t)
	store, err := envelope.NewStore(t.TempDir(), 3600, 65536)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	ready := make(peerInterestLog, 2)
	manager := gossip.NewManager(gossip.ManagerConfig{IdentityKey: nodeKey, Wallet: nodeWallet, Store: store,
		AllowedPeers: []string{memberID, publicID},
		Classes:      []gossip.PeerClass{{Name: "public", Peers: []string{publicID}, Exposure: "public", SendTopics: []string{"sample:"}}},
		Logger:       slog.New(slog.NewTextHandler(ready, &slog.HandlerOptions{Level: slog.LevelDebug})),
	})
	t.Cleanup(manager.Stop)
	mesh := httptest.NewServer(manager.MeshHandler())
	t.Cleanup(mesh.Close)
	member := gossip.NewManager(gossip.ManagerConfig{IdentityKey: memberKey, Wallet: memberWallet, LocalInterests: []string{"sample:"}})
	public := gossip.NewManager(gossip.ManagerConfig{IdentityKey: publicKey, Wallet: publicWallet, LocalInterests: []string{"sample:"}})
	t.Cleanup(member.Stop)
	t.Cleanup(public.Stop)
	memberReceived, publicReceived := make(chan string, 4), make(chan string, 4)
	member.SetOnEnvelopeHook(func(env *envelope.Envelope) { memberReceived <- env.Topic })
	public.SetOnEnvelopeHook(func(env *envelope.Envelope) { publicReceived <- env.Topic })
	endpoint := "ws" + strings.TrimPrefix(mesh.URL, "http")
	require.NoError(t, member.ConnectPeer(t.Context(), endpoint))
	require.NoError(t, public.ConnectPeer(t.Context(), endpoint))
	for range 2 {
		select {
		case <-ready:
		case <-time.After(5 * time.Second):
			t.Fatal("mesh interest did not reach the publishing node")
		}
	}

	srv := NewServer(ServerConfig{EnvelopeStore: store, GossipMgr: manager, AuthToken: "operator-token"})
	t.Cleanup(srv.Close)
	f := newScopedFixture(t, srv, 0)
	publisher := f.add(t, "publisher", []string{sidecar.ScopePublish}, nil)
	publishKey, err := ec.NewPrivateKey()
	require.NoError(t, err)
	publish := func(env *envelope.Envelope) scopedReply {
		raw, err := json.Marshal(env)
		require.NoError(t, err)
		return f.call(t, publisher, "POST", "/data", raw)
	}
	signed := func(topic string) *envelope.Envelope {
		env := &envelope.Envelope{Type: "data", Topic: topic, TTL: 60, Payload: `{"v":1}`, Timestamp: time.Now().Unix()}
		env.Sign(publishKey)
		return env
	}
	closed := signed("sample:closed")
	require.NoError(t, store.IngestFrom(closed, envelope.MemberOrigin()))
	require.Equal(t, http.StatusOK, publish(closed).status)
	select {
	case topic := <-memberReceived:
		require.Equal(t, closed.Topic, topic)
	case <-time.After(5 * time.Second):
		t.Fatal("member did not receive the closed-origin publish")
	}
	origin, ok := store.StoredOriginFor(closed)
	require.True(t, ok)
	require.Equal(t, envelope.EgressMembersOnly, origin.Floor)
	open := signed("sample:open")
	require.Equal(t, http.StatusOK, publish(open).status)
	select {
	case topic := <-publicReceived:
		require.Equal(t, open.Topic, topic, "closed publish reached public class")
	case <-time.After(5 * time.Second):
		t.Fatal("public peer did not receive the public control envelope")
	}
	select {
	case topic := <-publicReceived:
		t.Fatalf("unexpected public envelope %q", topic)
	case <-time.After(100 * time.Millisecond):
	}
	invalid := signed("sample:invalid")
	invalid.Payload = `{"v":2}`
	require.Equal(t, http.StatusUnprocessableEntity, publish(invalid).status)
}
