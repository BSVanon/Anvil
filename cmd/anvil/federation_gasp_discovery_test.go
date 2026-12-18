package main

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/api"
	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/overlay/federation"
	"github.com/BSVanon/Anvil/internal/overlay/peerhygiene"
	"github.com/BSVanon/Anvil/internal/overlay/provenance"
	anvilstorage "github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/overlay"
	admintoken "github.com/bsv-blockchain/go-sdk/overlay/admin-token"
	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/transaction/template/pushdrop"
	"github.com/bsv-blockchain/go-sdk/wallet"
)

func shipTestIdentity(t *testing.T, w wallet.Interface) string {
	t.Helper()
	key, err := w.GetPublicKey(t.Context(), wallet.GetPublicKeyArgs{IdentityKey: true}, "")
	if err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(key.PublicKey.Compressed())
}

func syncTestAdvert(t *testing.T, w wallet.Interface, protocol overlay.Protocol, domain, name string) *lookup.OutputListItem {
	t.Helper()
	lock, err := admintoken.NewOverlayAdminToken(w).Lock(t.Context(), protocol, domain, name)
	if err != nil {
		t.Fatal(err)
	}
	return syncTestAdvertOutput(t, lock)
}

func syncTestSHIPAdvertWithIdentity(t *testing.T, signer wallet.Interface, identity []byte, domain, topic string) *lookup.OutputListItem {
	t.Helper()
	pd := &pushdrop.PushDrop{Wallet: signer}
	lock, err := pd.Lock(t.Context(),
		[][]byte{[]byte(overlay.ProtocolSHIP), identity, []byte(domain), []byte(topic)},
		wallet.Protocol{SecurityLevel: wallet.SecurityLevelEveryAppAndCounterparty, Protocol: string(overlay.ProtocolSHIP.ID())},
		"1", wallet.Counterparty{Type: wallet.CounterpartyTypeAnyone}, true, true, pushdrop.LockBefore)
	if err != nil {
		t.Fatal(err)
	}
	return syncTestAdvertOutput(t, lock)
}

func syncTestAdvertOutput(t *testing.T, lock *script.Script) *lookup.OutputListItem {
	t.Helper()
	tx := transaction.NewTransaction()
	tx.AddOutput(&transaction.TransactionOutput{LockingScript: lock, Satoshis: 1})
	beef, err := transaction.NewBeefFromTransaction(tx)
	if err != nil {
		t.Fatal(err)
	}
	body, err := beef.AtomicBytes(tx.TxID())
	if err != nil {
		t.Fatal(err)
	}
	return &lookup.OutputListItem{Beef: body, OutputIndex: 0}
}

func TestSHIPDiscoveryPortFindsAdvertisedPeers(t *testing.T) {
	eng, _ := newMemberSyncEngine(t, false)
	self, mesh, foreign := newFederationTestWallet(t), newFederationTestWallet(t), newFederationTestWallet(t)
	const topic = "tm_declared"
	const meshURL, foreignURL = "https://peer-a.invalid", "https://peer-b.invalid"
	meshAd := syncTestAdvert(t, mesh, overlay.ProtocolSHIP, meshURL, topic)
	eng.LookupResolver = &publicationLookupResolver{answer: &lookup.LookupAnswer{
		Type: lookup.AnswerTypeOutputList,
		Outputs: []*lookup.OutputListItem{
			syncTestAdvert(t, self, overlay.ProtocolSHIP, eng.HostingURL, topic),
			syncTestAdvert(t, self, overlay.ProtocolSHIP, "https://old.invalid", topic),
			syncTestAdvert(t, mesh, overlay.ProtocolSHIP, eng.HostingURL, topic),
			meshAd, meshAd,
			syncTestAdvert(t, foreign, overlay.ProtocolSHIP, foreignURL, topic),
			syncTestAdvert(t, mesh, overlay.ProtocolSLAP, "https://slap.invalid", topic),
			{Beef: []byte("not a BEEF"), OutputIndex: 0},
		},
	}}
	identities := map[string]struct{}{shipTestIdentity(t, mesh): {}, shipTestIdentity(t, self): {}}
	// Mesh scope reads the same SHIP adverts from the node's local records.
	selfID, meshID := shipTestIdentity(t, self), shipTestIdentity(t, mesh)
	local := []federation.SHIPHost{{IdentityKey: selfID, Domain: eng.HostingURL}, {IdentityKey: selfID, Domain: "https://old.invalid"},
		{IdentityKey: meshID, Domain: eng.HostingURL}, {IdentityKey: meshID, Domain: meshURL}, {IdentityKey: meshID, Domain: meshURL},
		{IdentityKey: shipTestIdentity(t, foreign), Domain: foreignURL}}
	policy := gaspDiscoveryPolicy{
		self: strings.ToUpper(shipTestIdentity(t, self)), meshIdentities: func() map[string]struct{} { return identities },
		shipHosts: func(context.Context, string) ([]federation.SHIPHost, error) { return local, nil },
	}
	for _, tc := range []struct {
		scope string
		want  []string
	}{
		{config.GASPPeersMesh, []string{meshURL}},
		{config.GASPPeersSHIP, []string{meshURL, foreignURL}},
	} {
		t.Run(tc.scope, func(t *testing.T) {
			policy.scope = tc.scope
			peers, err := discoverSHIPSyncPeers(withGASPDiscoveryPolicy(t.Context(), policy), eng, topic)
			if err != nil || !slices.Equal(peers, tc.want) {
				t.Fatalf("peers = %v (err %v), want %v", peers, err, tc.want)
			}
		})
	}
}

func TestSHIPDiscoveryExcludesSelfAndInvalidIdentity(t *testing.T) {
	key, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	signer, err := wallet.NewCompletedProtoWallet(key)
	if err != nil {
		t.Fatal(err)
	}
	const topic = "tm_declared"
	const oldURL = "https://old.invalid"
	eng := newSyncConfigTestEngine([]string{topic}, nil, nil)
	for _, tc := range []struct {
		name     string
		self, ad []byte
	}{
		{"uncompressed advert", key.PubKey().Compressed(), key.PubKey().Uncompressed()},
		{"uncompressed local key", key.PubKey().Uncompressed(), key.PubKey().Compressed()},
		{"invalid advert key", key.PubKey().Compressed(), []byte{0xff}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eng.LookupResolver = &publicationLookupResolver{answer: &lookup.LookupAnswer{
				Type:    lookup.AnswerTypeOutputList,
				Outputs: []*lookup.OutputListItem{syncTestSHIPAdvertWithIdentity(t, signer, tc.ad, oldURL, topic)},
			}}
			// SHIP scope exercises identity checks without relying on a mesh match.
			ctx := withGASPDiscoveryPolicy(t.Context(), gaspDiscoveryPolicy{scope: config.GASPPeersSHIP, self: hex.EncodeToString(tc.self)})
			if peers, err := discoverSHIPSyncPeers(ctx, eng, topic); err != nil || len(peers) != 0 {
				t.Fatalf("SHIP discovery = %v (err %v), want no endpoints", peers, err)
			}
		})
	}
}

func TestMeshSHIPDiscoveryAcceptsAlternateIdentityEncodings(t *testing.T) {
	key, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	signer, err := wallet.NewCompletedProtoWallet(key)
	if err != nil {
		t.Fatal(err)
	}
	const peerURL = "https://mesh-peer.invalid"
	for _, tc := range []struct {
		name      string
		heartbeat string
		ad        string
	}{
		{"uppercase heartbeat", strings.ToUpper(hex.EncodeToString(key.PubKey().Compressed())), shipTestIdentity(t, signer)},
		{"uncompressed heartbeat and advert", hex.EncodeToString(key.PubKey().Uncompressed()), hex.EncodeToString(key.PubKey().Uncompressed())},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hb := signedGASPTestHeartbeat(key)
			hb.Pubkey = tc.heartbeat
			body, err := hb.Marshal()
			if err != nil {
				t.Fatal(err)
			}
			srv := api.NewServer(api.ServerConfig{EnvelopeStore: newGASPTestEnvelopeStore(t, t.TempDir())})
			t.Cleanup(srv.Close)
			response := httptest.NewRecorder()
			srv.Handler().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/data", bytes.NewReader(body)))
			if response.Code != http.StatusOK {
				t.Fatalf("POST /data = %d: %s", response.Code, response.Body)
			}
			eng := newSyncConfigTestEngine([]string{memberSyncTestTopic}, nil, nil)
			ctx := withGASPDiscoveryPolicy(t.Context(), gaspDiscoveryPolicy{
				scope: config.GASPPeersMesh, meshIdentities: srv.MeshPeerIdentities,
				shipHosts: func(context.Context, string) ([]federation.SHIPHost, error) {
					return []federation.SHIPHost{{IdentityKey: tc.ad, Domain: peerURL}}, nil
				},
			})
			if peers, err := discoverSHIPSyncPeers(ctx, eng, memberSyncTestTopic); err != nil || !slices.Equal(peers, []string{peerURL}) {
				t.Fatalf("mesh discovery = %v (err %v), want %s", peers, err, peerURL)
			}
		})
	}
}

func TestMeshSHIPDiscoveryUsesLocalHostsOnly(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(server.Close)
	eng, _ := newMemberSyncEngine(t, false)
	eng.HostingURL = "https://self.invalid"
	eng.LookupResolver = peerhygiene.NewResolver(overlay.NetworkMainnet, []string{server.URL}, newFederationTestLogger())
	a := shipTestIdentity(t, newFederationTestWallet(t))
	b := shipTestIdentity(t, newFederationTestWallet(t))
	self := shipTestIdentity(t, newFederationTestWallet(t))
	c, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	policy := gaspDiscoveryPolicy{scope: config.GASPPeersMesh, self: strings.ToUpper(self),
		meshIdentities: func() map[string]struct{} {
			return map[string]struct{}{a: {}, self: {}, hex.EncodeToString(c.PubKey().Compressed()): {}}
		},
	}
	t.Run("local hosts", func(t *testing.T) {
		policy := policy
		policy.shipHosts = func(_ context.Context, topic string) ([]federation.SHIPHost, error) {
			if topic != memberSyncTestTopic {
				t.Fatalf("local SHIP source queried for %q, want %q", topic, memberSyncTestTopic)
			}
			return []federation.SHIPHost{
				{IdentityKey: a, Domain: "https://a.invalid"},
				{IdentityKey: a, Domain: "https://a2.invalid"},
				{IdentityKey: b, Domain: "https://b.invalid"},
				{IdentityKey: self, Domain: "https://old.invalid"},
				{IdentityKey: a, Domain: eng.HostingURL},
				{IdentityKey: a},
				{IdentityKey: "invalid", Domain: "https://c.invalid"},
				{IdentityKey: hex.EncodeToString(c.PubKey().Uncompressed()), Domain: "https://c.invalid"},
				{IdentityKey: a, Domain: "https://a.invalid"},
			}, nil
		}
		peers, err := discoverSHIPSyncPeers(withGASPDiscoveryPolicy(t.Context(), policy), eng, memberSyncTestTopic)
		want := []string{"https://a.invalid", "https://a2.invalid", "https://c.invalid"}
		if err != nil || !slices.Equal(peers, want) || requests.Load() != 0 {
			t.Fatalf("peers = %v (err %v), requests = %d, want %v and zero requests", peers, err, requests.Load(), want)
		}
	})
	t.Run("missing source", func(t *testing.T) {
		requests.Store(0)
		peers, err := discoverSHIPSyncPeers(withGASPDiscoveryPolicy(t.Context(), policy), eng, memberSyncTestTopic)
		if peers != nil || err == nil || requests.Load() != 0 {
			t.Fatalf("peers = %v (err %v), requests = %d, want nil peers, an error, and zero requests", peers, err, requests.Load())
		}
	})
}

func TestStandardGASPSyncsLocalMeshSHIPHost(t *testing.T) {
	source, sourceStore := newMemberSyncEngine(t, false)
	spend := submitSpendAt(t, source, sourceStore, 1000, 100, provenance.IngressPublic)
	target, targetStore := newMemberSyncEngine(t, false)
	target.SyncConfiguration = map[string]engine.SyncConfiguration{memberSyncTestTopic: {Type: engine.SyncConfigurationSHIP, Concurrency: 1}}
	identity := shipTestIdentity(t, newFederationTestWallet(t))
	ctx := withGASPDiscoveryPolicy(t.Context(), gaspDiscoveryPolicy{
		scope:          config.GASPPeersMesh,
		meshIdentities: func() map[string]struct{} { return map[string]struct{}{identity: {}} },
		shipHosts: func(context.Context, string) ([]federation.SHIPHost, error) {
			return []federation.SHIPHost{{IdentityKey: identity, Domain: standardSyncPeer}}, nil
		},
	})
	client := &gaspPeerClient{handler: canonicalGASPMux(source)}
	if err := syncStandardPeersOnce(ctx, target, client, slog.Default(), nil, newGASPSyncBackoff(60, 60)); err != nil {
		t.Fatal(err)
	}
	if !held(t, targetStore, spend) {
		t.Fatal("the output served by the mesh peer was not admitted")
	}
}

type countingErrResolver struct {
	publicationLookupResolver
	mu       sync.Mutex
	queries  int
	question *lookup.LookupQuestion
	err      error
}

func (r *countingErrResolver) Query(_ context.Context, question *lookup.LookupQuestion) (*lookup.LookupAnswer, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.queries++
	r.question = question
	return nil, r.err
}

func TestSHIPDiscoveryQueriesDeclaredTopic(t *testing.T) {
	eng, _ := newMemberSyncEngine(t, false)
	failure := errors.New("tracker unavailable")
	resolver := &countingErrResolver{err: failure}
	eng.LookupResolver = resolver
	if peers, err := discoverSHIPSyncPeers(t.Context(), eng, memberSyncTestTopic); !errors.Is(err, failure) || len(peers) != 0 {
		t.Fatalf("peers = %v, err = %v, want the lookup error", peers, err)
	}
	if resolver.queries != 1 || resolver.question.Service != "ls_ship" {
		t.Fatalf("queries = %d, question = %+v, want one ls_ship lookup", resolver.queries, resolver.question)
	}
	var query struct {
		Topics []string `json:"topics"`
	}
	if err := json.Unmarshal(resolver.question.Query, &query); err != nil || !slices.Equal(query.Topics, []string{memberSyncTestTopic}) {
		t.Fatalf("query = %s, want only %s (err %v)", resolver.question.Query, memberSyncTestTopic, err)
	}
}

type slowDiscoveredGASPPeer struct{ starts []time.Time }

func (p *slowDiscoveredGASPPeer) Do(request *http.Request) (*http.Response, error) {
	p.starts = append(p.starts, time.Now())
	timer := time.NewTimer(20 * time.Millisecond)
	defer timer.Stop()
	select {
	case <-request.Context().Done():
		return nil, request.Context().Err()
	case <-timer.C:
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"UTXOList":[]}`))}, nil
	}
}

type fullDiscoveryTopic struct{}

func (fullDiscoveryTopic) RebuiltTopicStoredSize(string) (anvilstorage.TopicSize, bool, error) {
	return anvilstorage.TopicSize{Bytes: 1}, true, nil
}

func TestStandardGASPDiscoveredPeersRespectPacingDeadlineAndQuota(t *testing.T) {
	eng, _ := newMemberSyncEngine(t, false)
	eng.SyncConfiguration = map[string]engine.SyncConfiguration{memberSyncTestTopic: {Type: engine.SyncConfigurationSHIP}}
	answer := &lookup.LookupAnswer{Type: lookup.AnswerTypeOutputList}
	wallet := newFederationTestWallet(t)
	for i := range 12 {
		// Distinct URLs at the same authority share its pacing budget.
		url := fmt.Sprintf("https://remote.invalid/host-%d", i)
		answer.Outputs = append(answer.Outputs, syncTestAdvert(t, wallet, overlay.ProtocolSHIP, url, memberSyncTestTopic))
	}
	eng.LookupResolver = &publicationLookupResolver{answer: answer}
	client := &slowDiscoveredGASPPeer{}
	ctx := withGASPDiscoveryPolicy(t.Context(), gaspDiscoveryPolicy{scope: config.GASPPeersSHIP})
	ctx = withGASPPeerRequestLimiter(ctx, newGASPPeerRequestLimiter(2))
	deadline, cancel := context.WithTimeout(ctx, 1150*time.Millisecond)
	defer cancel()
	logger := newFederationTestLogger()
	backoff := newGASPSyncBackoff(60, 60)
	if err := syncStandardPeersOnce(deadline, eng, client, logger, nil, backoff); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("run error = %v, want the run deadline", err)
	}
	if n := len(client.starts); n < 3 || n > 4 {
		t.Fatalf("requests in the run = %d, want 3 or 4 at two per second", n)
	}
	if spacing := client.starts[2].Sub(client.starts[0]); spacing < 450*time.Millisecond {
		t.Fatalf("third request started after %v, want about 500ms or later", spacing)
	}

	resolver := &countingErrResolver{err: errors.New("full topic queried discovery")}
	eng.LookupResolver = resolver
	client.starts = nil
	ctx = withGASPTopicQuotaGate(ctx, newGASPTopicQuotaGate(fullDiscoveryTopic{}, 1))
	if err := syncStandardPeersOnce(ctx, eng, client, logger, nil, backoff); err != nil || resolver.queries != 0 || len(client.starts) != 0 {
		t.Fatalf("full topic: err = %v, lookups = %d, requests = %d, want none", err, resolver.queries, len(client.starts))
	}
}

func TestStandardGASPDiscoveryErrorContinuesToTheNextTopic(t *testing.T) {
	target, _ := newStandardSyncTarget(t)
	target.SyncConfiguration["tm_ship"] = engine.SyncConfiguration{Type: engine.SyncConfigurationSHIP, Concurrency: 1}
	failure := errors.New("tracker unreachable")
	target.LookupResolver = &countingErrResolver{err: failure}
	client := &statusSyncClient{status: http.StatusNoContent}
	for run := 0; run < 8; run++ {
		backoff := peerhygiene.NewSyncBackoff(time.Hour, 24*time.Hour)
		client.mu.Lock()
		client.paths = nil
		client.mu.Unlock()
		err := syncStandardPeersOnce(t.Context(), target, client, slog.New(slog.NewTextHandler(io.Discard, nil)), nil, backoff)
		if !errors.Is(err, failure) {
			t.Fatalf("run %d: err = %v, want the discovery failure", run, err)
		}
		client.mu.Lock()
		reached := len(client.paths)
		client.mu.Unlock()
		if reached == 0 {
			t.Fatalf("run %d: the configured peer was not pulled after a discovery failure", run)
		}
	}
}
