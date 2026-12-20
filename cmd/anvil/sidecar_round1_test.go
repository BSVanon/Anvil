package main

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/overlay/declared"
	"github.com/BSVanon/Anvil/internal/overlay/declared/admission"
	"github.com/BSVanon/Anvil/internal/overlay/declared/operations"
	"github.com/BSVanon/Anvil/internal/overlay/overlaytest"
	"github.com/BSVanon/Anvil/internal/overlay/v3engine"
	"github.com/BSVanon/Anvil/internal/sidecar"
	"github.com/BSVanon/Anvil/internal/txrelay"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/stretchr/testify/require"
)

func TestNamedPeerStartupLoadsDecisionBeforeStoringOrAdvancing(t *testing.T) {
	topic := "tm_bound"
	topics := map[string][]byte{topic: decisionTopics()[topic]}
	source, _, _, sourceStore := newDeclaredKnobEngineWithConfig(t, topics, nil, false, nil)
	sourceStore.SetClock(func() time.Time { return time.Unix(1000, 0) })
	body, tx := declaredKnobBEEF(t, 1)
	_, err := v3engine.Submit(t.Context(), source.Engine, overlay.TaggedBEEF{Beef: body, Topics: []string{topic}}, engine.SubmitModeHistorical, nil)
	require.NoError(t, err)
	peer := httptest.NewServer(canonicalGASPMux(source.Engine))
	defer peer.Close()

	entered, release := make(chan struct{}), make(chan struct{})
	var once, releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	filter := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/anvil/admit" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		once.Do(func() { close(entered) })
		select {
		case <-release:
		case <-r.Context().Done():
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer filter.Close()
	defer unblock()
	root := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(root, "wallet"), 0700))
	catalog := sidecar.BindingCatalog{AdmissionTopics: map[string]bool{topic: true}}
	saved := sidecar.New(root, nil)
	saved.SetBindingCatalog(catalog)
	entry := sidecar.DefaultEntry("filter", filter.URL)
	entry.AdmissionTopics = []string{topic}
	require.NoError(t, saved.Add(entry))

	key, err := ec.NewPrivateKey()
	require.NoError(t, err)
	cfg := &config.Config{}
	cfg.Node.DataDir = root
	cfg.Identity.WIF = key.Wif()
	cfg.Providers.Order = []string{"whatsonchain"}
	cfg.Overlay.EnableGASPSync = true
	cfg.Overlay.NamedPeers = []string{peer.URL}
	finished := &memberGASPStartupLog{Handler: newFederationTestLogger().Handler(), done: make(chan struct{})}
	rt := &nodeRuntime{cfg: cfg, logger: slog.New(finished), declaredBoot: operations.State{
		Loaded: []operations.Entry{{Manager: topic, Service: "ls_bound"}},
	}}
	defer rt.close()
	rt.initSidecars()
	target, _, _, store := newDeclaredKnobEngineWithConfig(t, topics, nil, false, func(c *v3engine.Config) { c.Sidecars = rt.sidecars })
	rt.v3Eng, rt.anvilStore = target.Engine, store
	rt.wireWallet()
	require.NotNil(t, rt.startGASP)
	rt.startGASP(gaspDiscoveryPolicy{})
	assertHeld := func() {
		t.Helper()
		_, err := store.FindOutput(t.Context(), &transaction.Outpoint{Txid: *tx.TxID(), Index: 0}, &topic, nil, false)
		require.ErrorIs(t, err, engine.ErrNotFound)
		score, after, err := store.GetMemberSyncCursor(t.Context(), peer.URL, topic)
		require.NoError(t, err)
		require.Zero(t, score)
		require.Nil(t, after)
		score, err = store.GetLastInteraction(t.Context(), peer.URL+"#anvil-public-fallback", topic)
		require.NoError(t, err)
		require.Zero(t, score)
	}
	select {
	case <-entered:
		assertHeld()
	case <-finished.done:
		assertHeld()
		t.Fatal("the initial named-peer run finished without applying the filter")
	case <-time.After(8 * time.Second):
		t.Fatal("the initial named-peer run did not reach the bound filter")
	}
	unblock()
	select {
	case <-finished.done:
		assertHeld()
	case <-time.After(6 * time.Second):
		t.Fatal("initial GASP did not finish after the filter returned unavailable")
	}
}

func TestEmptyDecisionDoesNotBroadcastOrSendSHIP(t *testing.T) {
	topic := "tm_bound"
	var partial atomic.Bool
	filter := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if partial.Load() {
			_, _ = w.Write([]byte(`{"admit":[1]}`))
		} else {
			_, _ = w.Write([]byte(`{"admit":[]}`))
		}
	}))
	defer filter.Close()
	reg, _ := overlayDecisionRegistry(t, filter.URL)
	var shipCalls atomic.Int32
	ship := httptest.NewUnstartedServer(nil)
	host := "http://" + ship.Listener.Addr().String()
	wallet := newFederationTestWallet(t)
	slap := syncTestAdvert(t, wallet, overlay.ProtocolSLAP, host, "ls_ship")
	advert := syncTestAdvert(t, wallet, overlay.ProtocolSHIP, host, topic)
	ship.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/lookup":
			var question lookup.LookupQuestion
			if json.NewDecoder(r.Body).Decode(&question) != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			output := slap
			if question.Service == "ls_ship" {
				output = advert
			}
			_ = json.NewEncoder(w).Encode(lookup.LookupAnswer{Type: lookup.AnswerTypeOutputList, Outputs: []*lookup.OutputListItem{output}})
		case "/submit":
			shipCalls.Add(1)
			if r.Header.Get("X-Topics") != `["tm_bound"]` {
				t.Errorf("unexpected SHIP topics %q", r.Header.Get("X-Topics"))
			}
			_ = json.NewEncoder(w).Encode(overlay.Steak{topic: &overlay.AdmittanceInstructions{OutputsToAdmit: []uint32{1}}})
		}
	})
	ship.Start()
	defer ship.Close()

	arc := &declaredKnobARC{}
	arcPosts := make(chan struct{}, 4)
	network := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		arc.ServeHTTP(w, r)
		if r.Method == http.MethodPost {
			arcPosts <- struct{}{}
		}
	}))
	defer network.Close()
	raw := declaredKnobJSON(topic, "all_outputs", "network_accepted")
	mempool := txrelay.NewMempool()
	var broadcasts *countedSDKBroadcaster
	h, _, _, store := newDeclaredKnobEngineWithConfig(t, map[string][]byte{topic: raw}, txrelay.NewARCClient(network.URL, ""), true,
		func(c *v3engine.Config) {
			c.Sidecars = reg
			broadcasts = &countedSDKBroadcaster{inner: c.Broadcaster}
			c.Broadcaster = broadcasts
		}, mempool)
	h.Engine.Advertiser = &legacyRecordingAdvertiser{}
	h.Engine.SLAPTrackers = []string{ship.URL}
	body, tx := declaredKnobBEEF(t, 2)
	arc.reset(tx.TxID().String(), "SEEN_ON_NETWORK", "")
	submit := func() overlay.Steak {
		t.Helper()
		steak, err := v3engine.Submit(t.Context(), h.Engine, overlay.TaggedBEEF{Beef: body, Topics: []string{topic}}, engine.SubmitModeCurrent, nil)
		require.NoError(t, err)
		return steak
	}
	require.Nil(t, submit()[topic].OutputsToAdmit)
	require.Zero(t, broadcasts.calls.Load(), "the SDK entry point is upstream of ARC queueing")
	_, found := mempool.Get(tx.TxID().String())
	require.False(t, found)
	posts, _, _ := arc.calls()
	require.Zero(t, posts)
	require.Zero(t, shipCalls.Load())

	partial.Store(true)
	body, tx = declaredKnobBEEF(t, 2)
	arc.reset(tx.TxID().String(), "SEEN_ON_NETWORK", "")
	require.Equal(t, []uint32{1}, submit()[topic].OutputsToAdmit)
	require.EqualValues(t, 1, broadcasts.calls.Load())
	_, found = mempool.Get(tx.TxID().String())
	require.True(t, found)
	for range 2 {
		select {
		case <-arcPosts:
		case <-time.After(3 * time.Second):
			t.Fatal("missing synchronous or queued ARC POST")
		}
	}
	posts, _, _ = arc.calls()
	require.Equal(t, 2, posts)
	require.EqualValues(t, 1, shipCalls.Load())
	_, err := store.FindOutput(t.Context(), &transaction.Outpoint{Txid: *tx.TxID(), Index: 0}, &topic, nil, false)
	require.ErrorIs(t, err, engine.ErrNotFound)
}

type countedSDKBroadcaster struct {
	inner transaction.Broadcaster
	calls atomic.Int32
}

func (b *countedSDKBroadcaster) Broadcast(tx *transaction.Transaction) (*transaction.BroadcastSuccess, *transaction.BroadcastFailure) {
	b.calls.Add(1)
	return b.inner.Broadcast(tx)
}

func (b *countedSDKBroadcaster) BroadcastCtx(ctx context.Context, tx *transaction.Transaction) (*transaction.BroadcastSuccess, *transaction.BroadcastFailure) {
	b.calls.Add(1)
	return b.inner.BroadcastCtx(ctx, tx)
}

func TestFilteredBroadcastIncludesMixedTopicsAndPriorCoins(t *testing.T) {
	var allow atomic.Bool
	filter := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		admit := []uint32{}
		if allow.Load() {
			admit = append(admit, 0)
		}
		_ = json.NewEncoder(w).Encode(map[string][]uint32{"admit": admit})
	}))
	defer filter.Close()
	reg, _ := overlayDecisionRegistry(t, filter.URL)
	network := httptest.NewServer(&declaredKnobARC{})
	defer network.Close()
	mempool := txrelay.NewMempool()
	h, _, _, store := newDeclaredKnobEngineWithConfig(t, decisionTopics(), txrelay.NewARCClient(network.URL, ""), true,
		func(c *v3engine.Config) { c.Sidecars = reg }, mempool)
	checkBroadcast := func(tx *transaction.Transaction) {
		t.Helper()
		_, found := mempool.Get(tx.TxID().String())
		require.True(t, found)
	}

	mixed, mixedTx := declaredKnobBEEF(t, 1)
	mixedResponse := submitDecision(h, mixed, `["tm_bound","tm_other"]`)
	require.Equalf(t, http.StatusOK, mixedResponse.Code, "%s", mixedResponse.Body.String())
	checkBroadcast(mixedTx)
	unbound, unboundTx := declaredKnobBEEF(t, 0)
	unboundResponse := submitDecision(h, unbound, `["tm_other"]`)
	require.Equalf(t, http.StatusOK, unboundResponse.Code, "%s", unboundResponse.Body.String())
	checkBroadcast(unboundTx)

	tagged := func(tx *transaction.Transaction) overlay.TaggedBEEF {
		t.Helper()
		beef, err := transaction.NewBeefFromTransaction(tx)
		require.NoError(t, err)
		body, err := beef.AtomicBytes(tx.TxID())
		require.NoError(t, err)
		return overlay.TaggedBEEF{Beef: body, Topics: []string{"tm_bound"}}
	}
	prior := overlaytest.SpendingTx(t, &transaction.TransactionOutput{Satoshis: 50_000, LockingScript: &script.Script{script.OpTRUE}})
	allow.Store(true)
	_, err := v3engine.Submit(t.Context(), h.Engine, tagged(prior), engine.SubmitModeHistorical, nil)
	require.NoError(t, err)
	allow.Store(false)
	spend := transaction.NewTransaction()
	spend.AddInputFromTx(prior, 0, nil)
	spend.Inputs[0].UnlockingScript = &script.Script{}
	spend.AddOutput(&transaction.TransactionOutput{Satoshis: 1, LockingScript: &script.Script{script.OpFALSE}})
	steak, err := v3engine.Submit(t.Context(), h.Engine, tagged(spend), engine.SubmitModeCurrent, nil)
	require.NoError(t, err)
	require.Nil(t, steak["tm_bound"].OutputsToAdmit)
	require.Contains(t, steak["tm_bound"].CoinsRemoved, uint32(0))
	checkBroadcast(spend)
	topic := "tm_bound"
	_, err = store.FindOutput(t.Context(), &transaction.Outpoint{Txid: *prior.TxID(), Index: 0}, &topic, nil, false)
	require.ErrorIs(t, err, engine.ErrNotFound)
}

func TestEmptyDecisionPreservesPriorCoinRemoval(t *testing.T) {
	filter := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"admit":[]}`))
	}))
	defer filter.Close()
	reg, _ := overlayDecisionRegistry(t, filter.URL)
	d, err := declared.Parse(declaredKnobJSON("tm_bound", "all_outputs", "network_accepted"))
	require.NoError(t, err)
	manager := admission.NewTopicManager(d)
	manager.SetSidecar(reg)
	calls := 0
	manager.SetNetworkCheck(func(context.Context, *transaction.Beef, *chainhash.Hash) error {
		calls++
		return nil
	})
	body, tx := declaredKnobBEEF(t, 1)
	beef, _, _, err := transaction.ParseBeef(body)
	require.NoError(t, err)
	instructions, err := manager.IdentifyAdmissibleOutputs(t.Context(), beef, tx.TxID(), []uint32{0})
	require.NoError(t, err)
	require.Nil(t, instructions.OutputsToAdmit)
	require.Equal(t, []uint32{0}, instructions.CoinsRemoved)
	require.Equal(t, []uint32{}, instructions.CoinsToRetain)
	require.Equal(t, 1, calls)
}
