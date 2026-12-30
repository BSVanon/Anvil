package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/api"
	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/BSVanon/Anvil/internal/gossip"
	"github.com/BSVanon/Anvil/internal/headers"
	"github.com/BSVanon/Anvil/internal/mempool"
	"github.com/BSVanon/Anvil/internal/messaging"
	"github.com/BSVanon/Anvil/internal/overlay/federation"
	"github.com/BSVanon/Anvil/internal/overlay/provenance"
	"github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/BSVanon/Anvil/internal/sidecar"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	sdkwallet "github.com/bsv-blockchain/go-sdk/wallet"
	p2phash "github.com/libsv/go-p2p/chaincfg/chainhash"
	"github.com/libsv/go-p2p/wire"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb"
)

func TestSidecarInitialMeshAndGASPReachEventsOnlySubscribers(t *testing.T) {
	data := t.TempDir()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	addr := listener.Addr().String()
	require.NoError(t, listener.Close())
	require.NoError(t, os.WriteFile(filepath.Join(data, "sidecar-control.json"), []byte(fmt.Sprintf(`{"listen":%q}`, addr)), 0600))
	entry := sidecar.DefaultEntry("observer", "http://127.0.0.1:1")
	entry.Events = []string{"overlay.admitted"}
	require.NoError(t, sidecar.New(data, nil).Add(entry))
	secret, ok := sidecar.NewSecrets(data).Secret(entry.Name)
	require.True(t, ok)
	meshEntry := sidecar.DefaultEntry("mesh-observer", "http://127.0.0.1:1")
	meshEntry.Events = []string{"envelope.stored"}
	require.NoError(t, sidecar.New(data, nil).Add(meshEntry))
	meshSecret, ok := sidecar.NewSecrets(data).Secret(meshEntry.Name)
	require.True(t, ok)

	source, sourceStore := newMemberSyncEngine(t, false)
	outpoint := submitSpendAt(t, source, sourceStore, 1000, 100, provenance.IngressPublic)
	target, targetStore := newMemberSyncEngine(t, false)
	target.SyncConfiguration = map[string]engine.SyncConfiguration{memberSyncTestTopic: {Type: engine.SyncConfigurationSHIP, Concurrency: 1}}
	identity := shipTestIdentity(t, newFederationTestWallet(t))
	logger := newFederationTestLogger()
	cfg := &config.Config{Node: config.NodeConfig{DataDir: data, APIListen: "127.0.0.1:0"}}
	cfg.Overlay.GASPPeers = config.GASPPeersMesh
	rt := &nodeRuntime{cfg: cfg, logger: logger, anvilStore: targetStore,
		envStore: newGASPTestEnvelopeStore(t, data), spends: &spendVerification{}}
	t.Cleanup(rt.close)
	key, err := ec.NewPrivateKey()
	require.NoError(t, err)
	firstMesh := &envelope.Envelope{Type: "data", Topic: "test:first-mesh", Payload: "first", TTL: 60, Timestamp: time.Now().Unix()}
	firstMesh.Sign(key)
	sender := gossip.NewManager(gossip.ManagerConfig{Wallet: sdkwallet.NewTestWalletForRandomKey(t),
		Store: newGASPTestEnvelopeStore(t, t.TempDir()), Logger: logger})
	t.Cleanup(sender.Stop)
	received := make(chan struct{}, 1)
	receiver := gossip.NewManager(gossip.ManagerConfig{Wallet: sdkwallet.NewTestWalletForRandomKey(t),
		Store: rt.envStore, Logger: logger, LocalInterests: []string{firstMesh.Topic},
		OnEnvelope: func(*envelope.Envelope) { received <- struct{}{} }})
	t.Cleanup(receiver.Stop)
	meshServer := httptest.NewServer(sender.MeshHandler())
	t.Cleanup(meshServer.Close)
	rt.startMesh = func() {
		require.NoError(t, receiver.ConnectPeer(t.Context(), "ws"+strings.TrimPrefix(meshServer.URL, "http")))
		require.Eventually(t, func() bool { return len(sender.Interests()) == 1 }, 5*time.Second, 10*time.Millisecond)
		sender.BroadcastEnvelope(firstMesh)
		select {
		case <-received:
		case <-time.After(5 * time.Second):
			t.Fatal("first mesh envelope did not arrive")
		}
	}
	rt.startGASP = func(policy gaspDiscoveryPolicy) {
		// Run the first sync synchronously to exercise the earliest possible
		// commit, using the real sync and storage paths with an in-process peer.
		policy.meshIdentities = func() map[string]struct{} { return map[string]struct{}{identity: {}} }
		policy.shipHosts = func(context.Context, string) ([]federation.SHIPHost, error) {
			return []federation.SHIPHost{{IdentityKey: identity, Domain: standardSyncPeer}}, nil
		}
		ctx := withGASPDiscoveryPolicy(t.Context(), policy)
		peer := &gaspPeerClient{handler: canonicalGASPMux(source)}
		require.NoError(t, syncStandardPeersOnce(ctx, target, peer, logger, nil, newGASPSyncBackoff(60, 60)))
	}
	rt.wireAPI()
	require.True(t, held(t, targetStore, outpoint))

	client := &http.Client{Timeout: 5 * time.Second}
	t.Cleanup(client.CloseIdleConnections)
	var id uint64
	checkEvent := func(entry sidecar.Entry, secret, family, marker, expected string) {
		var after uint64
		require.EventuallyWithT(t, func(c *assert.CollectT) {
			id++
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet,
				fmt.Sprintf("http://%s/sidecar/v1/events?wait=1&after=%d", addr, after), nil)
			require.NoError(c, err)
			fields := sidecar.RequestFields{Method: req.Method, Path: req.URL.EscapedPath(), RawQuery: req.URL.RawQuery,
				Name: entry.Name, Timestamp: time.Now().Unix(), RequestID: fmt.Sprintf("%016x", id), BodySHA256: sha256.Sum256(nil)}
			req.Header.Set(sidecar.HeaderName, fields.Name)
			req.Header.Set(sidecar.HeaderTimestamp, strconv.FormatInt(fields.Timestamp, 10))
			req.Header.Set(sidecar.HeaderRequestID, fields.RequestID)
			req.Header.Set(sidecar.HeaderSignature, sidecar.SignRequest(secret, fields))
			resp, err := client.Do(req)
			require.NoError(c, err)
			defer resp.Body.Close()
			require.Equal(c, http.StatusOK, resp.StatusCode)
			var page struct {
				Events []sidecar.Event
				Next   uint64
			}
			require.NoError(c, json.NewDecoder(resp.Body).Decode(&page))
			after = page.Next
			for _, event := range page.Events {
				if event.Family == family && bytes.Contains(event.Data, []byte(marker)) {
					require.JSONEq(c, expected, string(event.Data))
					return
				}
			}
			c.Errorf("initial delivery has no %s event in page %+v", family, page.Events)
		}, 5*time.Second, 10*time.Millisecond)
	}
	checkEvent(entry, secret, "overlay.admitted", outpoint.Txid.String(), fmt.Sprintf(`{"topic":%q,"txid":%q,"outputs":[%d]}`,
		memberSyncTestTopic, outpoint.Txid.String(), outpoint.Index))
	checkEvent(meshEntry, meshSecret, "envelope.stored", firstMesh.Topic, fmt.Sprintf(`{"topic":%q,"hash":%q,"signer":%q,"private":false}`,
		firstMesh.Topic, envelope.HashEnvelope(firstMesh.Topic, firstMesh.Pubkey, firstMesh.Payload, firstMesh.Timestamp), firstMesh.Pubkey))
}

func TestSidecarEventsFromDaemonStores(t *testing.T) {
	data := t.TempDir()
	envs, err := envelope.NewStore(filepath.Join(data, "data"), 3600, 1024)
	require.NoError(t, err)
	t.Cleanup(func() { _ = envs.Close() })
	msgs, err := messaging.NewStore(filepath.Join(data, "messages"), messaging.Options{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = msgs.Close() })
	chain, err := headers.NewTestStore(filepath.Join(data, "headers"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = chain.Close() })
	overlayDB, err := leveldb.OpenFile(filepath.Join(data, "overlay"), nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = overlayDB.Close() })

	watcher := mempool.NewWatcher(nil, slog.Default())
	store := storage.New(overlayDB)
	rt := &nodeRuntime{
		cfg:      &config.Config{Node: config.NodeConfig{DataDir: data, APIListen: ":65535"}},
		envStore: envs, msgStore: msgs, headerStore: chain, anvilStore: store, mpool: &mempoolComponents{watcher: watcher},
	}
	srv := api.NewServer(api.ServerConfig{})
	t.Cleanup(srv.Close)

	reserved, err := net.Listen("tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	addr := reserved.Addr().String()
	require.NoError(t, reserved.Close())
	require.NoError(t, os.WriteFile(filepath.Join(data, "sidecar-control.json"), []byte(fmt.Sprintf(`{"listen":%q}`, addr)), 0600))
	entry := sidecar.DefaultEntry("demo", "http://127.0.0.1:1")
	entry.Events = []string{"envelope.stored", "message.received", "watch.tx", "overlay.admitted", "chain.tip", "chain.reorg"}
	require.NoError(t, sidecar.New(data, nil).Add(entry))
	secret, ok := sidecar.NewSecrets(data).Secret(entry.Name)
	require.True(t, ok)

	signer, err := ec.NewPrivateKey()
	require.NoError(t, err)
	rt.loadSidecars()
	early := &envelope.Envelope{Type: "data", Topic: "test:early", Payload: "before hooks", Durable: true, Timestamp: time.Now().Unix()}
	early.Sign(signer)
	require.NoError(t, envs.Ingest(early))

	rt.prepareSidecars(srv)()
	t.Cleanup(rt.close)

	recipient, err := ec.NewPrivateKey()
	require.NoError(t, err)
	env := &envelope.Envelope{Type: "data", Topic: "test:events", Payload: "private payload", Private: true, Durable: true, Timestamp: time.Now().Unix()}
	require.Error(t, envs.Ingest(env))
	env.Sign(signer)
	require.NoError(t, envs.Ingest(env))
	msg := &messaging.Message{Sender: env.Pubkey, Recipient: hex.EncodeToString(recipient.PubKey().Compressed()), MessageBox: "inbox", Body: "private message"}
	id, err := msgs.Send(msg, "")
	require.NoError(t, err)
	_, err = msgs.Send(msg, "") // already stored under this recipient and ID
	require.NoError(t, err)

	const address = "1A1zP1eP5QGefi2DMPTfTL5SLmv7DivfNa"
	require.NoError(t, watcher.Add(address))
	script, err := hex.DecodeString("76a91462e907b15cbf27d5425399ebf6f0fb50ebb88f1888ac")
	require.NoError(t, err)
	tx := wire.NewMsgTx(1)
	tx.AddTxIn(wire.NewTxIn(wire.NewOutPoint(&p2phash.Hash{}, 0), nil))
	tx.AddTxOut(wire.NewTxOut(500, script))
	var raw bytes.Buffer
	require.NoError(t, tx.Serialize(&raw))
	watchHash := tx.TxHash()
	watcher.CheckTx(watchHash, raw.Bytes())

	overlayHash := &chainhash.Hash{1, 2}
	require.NoError(t, store.InsertOutputs(context.Background(), "tm_sample", overlayHash, []uint32{1, 1, 5}, nil, nil, nil))
	require.ErrorIs(t, store.InsertOutputs(context.Background(), "tm_sample", overlayHash, []uint32{1, 5}, nil, nil, nil), storage.ErrAppliedInFlight)

	genesis, err := chain.HashAtHeight(0)
	require.NoError(t, err)
	first := wire.NewBlockHeader(1, genesis, &p2phash.Hash{1}, 0x1d00ffff, 10)
	first.Timestamp = time.Unix(1231006506, 0)
	require.NoError(t, chain.AddHeaders(1, []*wire.BlockHeader{first}))
	fork := wire.NewBlockHeader(1, genesis, &p2phash.Hash{2}, 0x1d00ffff, 20)
	fork.Timestamp = first.Timestamp
	forkHash := fork.BlockHash()
	tip := wire.NewBlockHeader(1, &forkHash, &p2phash.Hash{3}, 0x1d00ffff, 21)
	tip.Timestamp = fork.Timestamp.Add(10 * time.Minute)
	adopted, _, err := chain.ReorgTo([]*wire.BlockHeader{fork, tip})
	require.NoError(t, err)
	require.True(t, adopted)

	want := []struct {
		family string
		data   map[string]any
	}{
		{"envelope.stored", map[string]any{"topic": env.Topic, "hash": envelope.HashEnvelope(env.Topic, env.Pubkey, env.Payload, env.Timestamp), "signer": env.Pubkey, "private": true}},
		{"message.received", map[string]any{"recipient": msg.Recipient, "message_id": id}},
		{"watch.tx", map[string]any{"address": address, "txid": watchHash.String()}},
		{"overlay.admitted", map[string]any{"topic": "tm_sample", "txid": overlayHash.String(), "outputs": []int{1, 5}}},
		{"chain.tip", map[string]any{"height": 1, "hash": first.BlockHash().String()}},
		{"chain.reorg", map[string]any{"height": 2, "hash": tip.BlockHash().String(), "depth": 1}},
		{"chain.tip", map[string]any{"height": 2, "hash": tip.BlockHash().String()}},
	}
	client := &http.Client{Timeout: 5 * time.Second}
	t.Cleanup(client.CloseIdleConnections)
	var requestID uint64
	request := func(after int) *http.Response {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, fmt.Sprintf("http://%s/sidecar/v1/events?after=%d&limit=1&wait=2", addr, after), nil)
		require.NoError(t, err)
		// Authenticate each real request over the separate control socket.
		requestID++
		fields := sidecar.RequestFields{
			Method: req.Method, Path: req.URL.EscapedPath(), RawQuery: req.URL.RawQuery, Name: entry.Name,
			Timestamp: time.Now().Unix(), RequestID: fmt.Sprintf("%016x", requestID), BodySHA256: sha256.Sum256(nil),
		}
		req.Header.Set(sidecar.HeaderName, entry.Name)
		req.Header.Set(sidecar.HeaderTimestamp, strconv.FormatInt(fields.Timestamp, 10))
		req.Header.Set(sidecar.HeaderRequestID, fields.RequestID)
		req.Header.Set(sidecar.HeaderSignature, sidecar.SignRequest(secret, fields))
		resp, err := client.Do(req)
		require.NoError(t, err)
		return resp
	}
	read := func(after int) sidecar.Event {
		t.Helper()
		for range 5 {
			resp := request(after)
			body, err := io.ReadAll(resp.Body)
			resp.Body.Close()
			require.NoError(t, err)
			if resp.StatusCode == http.StatusServiceUnavailable {
				require.Contains(t, string(body), "ERR_SIDECAR_JOURNAL_OPENING")
				require.Equal(t, "1", resp.Header.Get("Retry-After"))
				time.Sleep(time.Second)
				continue
			}
			require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
			var page struct{ Events []sidecar.Event }
			require.NoError(t, json.Unmarshal(body, &page))
			require.Len(t, page.Events, 1)
			return page.Events[0]
		}
		t.Fatal("sidecar journal did not open")
		return sidecar.Event{}
	}
	for i, expected := range want {
		event := read(i)
		require.Equal(t, uint64(i+1), event.Seq)
		require.Equal(t, expected.family, event.Family)
		data, err := json.Marshal(expected.data)
		require.NoError(t, err)
		require.JSONEq(t, string(data), string(event.Data))
	}
}
