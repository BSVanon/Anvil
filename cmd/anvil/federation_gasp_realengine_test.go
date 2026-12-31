package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/overlay/declared"
	declaredlookup "github.com/BSVanon/Anvil/internal/overlay/declared/lookup"
	"github.com/BSVanon/Anvil/internal/overlay/federation"
	"github.com/BSVanon/Anvil/internal/overlay/health"
	"github.com/BSVanon/Anvil/internal/overlay/overlaytest"
	"github.com/BSVanon/Anvil/internal/overlay/peerhygiene"
	"github.com/BSVanon/Anvil/internal/overlay/provenance"
	anvilstorage "github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/BSVanon/Anvil/internal/overlay/v3engine"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/gasp"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb"
)

func TestRealEngineSHIPDiscoveryCatchesUpRestartedDeclaredTopic(t *testing.T) {
	const topic, service = "tm_net", "ls_net"
	topics := map[string][]byte{topic: declaredKnobJSON(topic, "all_outputs", "")}
	db, err := leveldb.OpenFile(filepath.Join(t.TempDir(), "source"), nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	sourceStore := anvilstorage.New(db)
	a, _, _, _ := newDeclaredKnobEngineWithConfig(t, topics, nil, false, func(cfg *v3engine.Config) {
		cfg.Storage = sourceStore
		cfg.LookupDB = db
	})
	aMux := canonicalGASPMux(a.Engine)
	aMux.HandleFunc("/lookup", a.Lookup)
	aServer := httptest.NewServer(aMux)
	defer aServer.Close()
	a.Engine.HostingURL = aServer.URL
	aWallet := newFederationTestWallet(t)
	for _, ad := range []struct {
		protocol              overlay.Protocol
		manager, lookup, name string
	}{
		{overlay.ProtocolSHIP, "tm_ship", "ls_ship", topic},
		{overlay.ProtocolSLAP, "tm_slap", "ls_slap", "ls_ship"},
	} {
		advert := syncTestAdvert(t, aWallet, ad.protocol, aServer.URL, ad.name)
		beef, _, txid, err := transaction.ParseBeef(advert.Beef)
		if err != nil {
			t.Fatal(err)
		}
		if err := sourceStore.InsertOutputs(t.Context(), ad.manager, txid, []uint32{0}, nil, beef, nil); err != nil {
			t.Fatal(err)
		}
		service, ok := a.Engine.GetLookupService(ad.lookup)
		if !ok {
			t.Fatalf("missing lookup service %s", ad.lookup)
		}
		if err := service.OutputAdmittedByTopic(t.Context(), &engine.OutputAdmittedByTopic{
			Topic: ad.manager, OutputIndex: 0, AtomicBEEF: advert.Beef,
		}); err != nil {
			t.Fatal(err)
		}
		require.NoError(t, sourceStore.InsertAppliedTransaction(t.Context(), &overlay.AppliedTransaction{Topic: ad.manager, Txid: txid}))
	}

	body, tx := declaredKnobBEEF(t, 1)
	sourceStore.SetClock(func() time.Time { return time.Unix(1000, 0) })
	submitDeclaredKnobGASP(t, a.Engine, body)
	// Include a legacy source output that the current declaration refuses.
	batch := new(leveldb.Batch)
	putLegacyOutput(t, batch, topic, identityTPoint(tx, 1), 1000, 0, false)
	require.NoError(t, db.Write(batch, nil))

	for _, alreadyHeld := range []struct {
		name string
		held bool
	}{{"fresh pull", false}, {"already held", true}} {
		t.Run(alreadyHeld.name, func(t *testing.T) {
			assertDeclaredGASPCatchUp(t, topic, service, aServer.URL, shipTestIdentity(t, aWallet), aMux, body, tx, alreadyHeld.held)
		})
	}
}

func assertDeclaredGASPCatchUp(t *testing.T, topic, service, sourceURL, sourceIdentity string, source http.Handler, body []byte, tx *transaction.Transaction, held bool) {
	t.Helper()
	prior := health.Default.Snapshot().DeclaredReindexSuggested
	t.Cleanup(func() { health.Default.SetDeclaredReindexSuggested(prior) })
	var index *declaredlookup.LookupService
	b, _, _, _ := newDeclaredKnobEngineWithConfig(t, map[string][]byte{topic: declaredKnobJSON(topic, "all_outputs", "")}, nil, false, func(cfg *v3engine.Config) {
		cfg.OnDeclaredLoad = func(_ []declared.Loaded, _ []declared.Refused, services map[string]*declaredlookup.LookupService, _ map[string]bool) {
			index = services[service]
		}
	})
	if index == nil {
		t.Fatal("declared index was not loaded")
	}
	if held {
		submitDeclaredKnobGASP(t, b.Engine, body)
	}
	assertClean := func(stage string) {
		t.Helper()
		if dirty, err := index.IsDirty(); dirty || err != nil {
			t.Errorf("%s sync: declared index dirty=%v, err=%v", stage, dirty, err)
		}
		if got := health.Default.Snapshot().DeclaredReindexSuggested; slices.Contains(got, topic) {
			t.Errorf("%s sync: reindex suggested for %s: %v", stage, topic, got)
		}
	}
	assertClean("before")
	bServer := httptest.NewServer(http.HandlerFunc(b.Lookup))
	defer bServer.Close()
	b.Engine.HostingURL = bServer.URL
	b.Engine.SyncConfiguration = buildSyncConfiguration(b.Engine, nil)
	for name := range b.Engine.SyncConfiguration {
		if name != topic {
			delete(b.Engine.SyncConfiguration, name)
		}
	}
	identities := map[string]struct{}{sourceIdentity: {}}
	ctx := withGASPDiscoveryPolicy(t.Context(), gaspDiscoveryPolicy{
		scope: config.GASPPeersMesh, meshIdentities: func() map[string]struct{} { return identities },
		shipHosts: func(context.Context, string) ([]federation.SHIPHost, error) {
			return []federation.SHIPHost{{IdentityKey: sourceIdentity, Domain: sourceURL}}, nil
		},
	})
	client := &outpointCountingClient{handler: source}
	if err := syncStandardPeersOnce(ctx, b.Engine, client, slog.Default(), nil, newGASPSyncBackoff(60, 60)); err != nil {
		t.Fatal(err)
	}
	facilitator := peerhygiene.BoundedFacilitator{Client: bServer.Client()}
	answer, err := facilitator.Lookup(
		t.Context(), bServer.URL, &lookup.LookupQuestion{Service: service, Query: json.RawMessage("{}")},
	)
	if err != nil || answer == nil || len(answer.Outputs) != 1 {
		t.Fatalf("restarted node lookup = %+v (err %v), want one admitted output", answer, err)
	}
	_, _, got, err := transaction.ParseBeef(answer.Outputs[0].Beef)
	if err != nil || got == nil || *got != *tx.TxID() || answer.Outputs[0].OutputIndex != 0 {
		t.Fatalf("lookup output = %v:%d (err %v), want %v:0", got, answer.Outputs[0].OutputIndex, err, tx.TxID())
	}
	if client.requests(transaction.Outpoint{Txid: *tx.TxID(), Index: 1}) == 0 {
		t.Fatal("the inadmissible output was never fetched")
	}
	if fetched := client.requests(transaction.Outpoint{Txid: *tx.TxID(), Index: 0}) > 0; fetched == held {
		t.Fatalf("admissible output fetched=%v with receiver already holding it=%v", fetched, held)
	}
	assertClean("after")
}

// graphTestManager is a topic that admits output 0 of chosen transactions
// only: always for an "always" transaction, and for a "needsCoin" one only when
// it spends a coin the topic already admitted.
type graphTestManager struct {
	always    map[chainhash.Hash]bool
	needsCoin map[chainhash.Hash]bool
}

func (m graphTestManager) IdentifyAdmissibleOutputs(_ context.Context, _ *transaction.Beef, txid *chainhash.Hash, previousCoins []uint32) (overlay.AdmittanceInstructions, error) {
	if m.always[*txid] || (m.needsCoin[*txid] && len(previousCoins) > 0) {
		return overlay.AdmittanceInstructions{OutputsToAdmit: []uint32{0}}, nil
	}
	return overlay.AdmittanceInstructions{}, nil
}

func (graphTestManager) IdentifyNeededInputs(context.Context, *transaction.Beef, *chainhash.Hash) ([]*transaction.Outpoint, error) {
	return nil, nil
}
func (graphTestManager) GetDocumentation() string       { return "" }
func (graphTestManager) GetMetaData() *overlay.MetaData { return &overlay.MetaData{} }

// outpointCountingClient serves GASP from a handler and counts the node
// requests by the outpoint asked for.
type outpointCountingClient struct {
	handler http.Handler

	mu    sync.Mutex
	asked map[transaction.Outpoint]int
}

func (c *outpointCountingClient) Do(request *http.Request) (*http.Response, error) {
	if request.URL.Path == "/requestForeignGASPNode" {
		body, err := io.ReadAll(request.Body)
		if err != nil {
			return nil, err
		}
		request.Body = io.NopCloser(bytes.NewReader(body))
		var wire gasp.NodeRequest
		if json.Unmarshal(body, &wire) == nil && wire.Txid != nil {
			c.mu.Lock()
			if c.asked == nil {
				c.asked = make(map[transaction.Outpoint]int)
			}
			c.asked[transaction.Outpoint{Txid: *wire.Txid, Index: wire.OutputIndex}]++
			c.mu.Unlock()
		}
	}
	return syncHandlerClient{handler: c.handler}.Do(request)
}

func (c *outpointCountingClient) requests(outpoint transaction.Outpoint) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.asked[outpoint]
}

// unminedSpend is a transaction spending output 0 of parent, unmined, with one
// output of the given amount.
func unminedSpend(parent *transaction.Transaction, sats uint64) *transaction.Transaction {
	lock := script.Script{script.OpTRUE}
	empty := script.Script{}
	tx := transaction.NewTransaction()
	tx.AddInputFromTx(parent, 0, nil)
	tx.Inputs[0].UnlockingScript = &empty
	tx.AddOutput(&transaction.TransactionOutput{Satoshis: sats, LockingScript: &lock})
	return tx
}

func submitGraphTx(t *testing.T, eng *engine.Engine, store *anvilstorage.Storage, tx *transaction.Transaction, at int64) {
	t.Helper()
	store.SetClock(func() time.Time { return time.Unix(at, 0) })
	beef, err := transaction.NewBeefFromTransaction(tx)
	if err != nil {
		t.Fatal(err)
	}
	atomic, err := beef.AtomicBytes(tx.TxID())
	if err != nil {
		t.Fatal(err)
	}
	submitMemberFixTx(t, eng, tx, atomic, provenance.IngressPublic)
}

func syncGraphTarget(t *testing.T, source *engine.Engine, target *engine.Engine, client http.Handler) *outpointCountingClient {
	t.Helper()
	counting := &outpointCountingClient{handler: client}
	backoff := peerhygiene.NewSyncBackoff(time.Hour, 24*time.Hour)
	if err := syncStandardPeersOnce(t.Context(), target, counting, slog.Default(), nil, backoff); err != nil {
		t.Fatalf("standard sync: %v", err)
	}
	return counting
}

// The real engine and storage, a topic that admits only the roots, and several
// unmined roots that spend one unmined plain parent the topic never admits.
// Every root must end up held, and the shared parent is fetched from the peer
// once. Before the root-only traversal each root's dependency walk completed
// the parent as a graph of its own, which the topic refused, and refused the
// advert with it.
func TestRealEngineAdmitsRootsSharingAnUnadmittedUnminedParent(t *testing.T) {
	source, sourceStore := newMemberSyncEngine(t, false)
	lock := script.Script{script.OpTRUE}
	parent := overlaytest.SpendingTx(t, &transaction.TransactionOutput{Satoshis: 90_000, LockingScript: &lock})
	parentOut := transaction.Outpoint{Txid: *parent.TxID(), Index: 0}
	manager := graphTestManager{always: map[chainhash.Hash]bool{}}
	var roots []transaction.Outpoint
	for i := 0; i < 4; i++ {
		root := unminedSpend(parent, 80_000-uint64(i))
		submitGraphTx(t, source, sourceStore, root, int64(1000+i))
		manager.always[*root.TxID()] = true
		roots = append(roots, transaction.Outpoint{Txid: *root.TxID(), Index: 0})
	}
	target, targetStore := newStandardSyncTarget(t)
	target.RegisterTopicManager(memberSyncTestTopic, manager)

	client := syncGraphTarget(t, source, target, canonicalGASPMux(source))
	for _, root := range roots {
		if !held(t, targetStore, root) {
			t.Fatalf("root %s was not admitted", root)
		}
	}
	if held(t, targetStore, parentOut) {
		t.Fatal("the parent the topic does not admit was stored as an output")
	}
	if got := client.requests(parentOut); got != 1 {
		t.Fatalf("the shared parent was requested %d times, want once", got)
	}
}

// A topic whose admission of the root needs an ancestor the same graph admits:
// the ancestor is not held when the root is checked (only the root's graph is
// completed), so the anchor check must count the graph's own admitted coins.
func TestRealEngineAdmitsARootThatNeedsATopicalAncestorInItsGraph(t *testing.T) {
	source, sourceStore := newMemberSyncEngine(t, false)
	lock := script.Script{script.OpTRUE}
	ancestor := overlaytest.SpendingTx(t, &transaction.TransactionOutput{Satoshis: 90_000, LockingScript: &lock})
	root := unminedSpend(ancestor, 80_000)
	submitGraphTx(t, source, sourceStore, root, 1000)
	rootOut := transaction.Outpoint{Txid: *root.TxID(), Index: 0}
	manager := graphTestManager{
		always:    map[chainhash.Hash]bool{*ancestor.TxID(): true},
		needsCoin: map[chainhash.Hash]bool{*root.TxID(): true},
	}
	target, targetStore := newStandardSyncTarget(t)
	target.RegisterTopicManager(memberSyncTestTopic, manager)

	syncGraphTarget(t, source, target, canonicalGASPMux(source))
	if !held(t, targetStore, rootOut) {
		t.Fatal("a root that needs a topical ancestor of its own graph was not admitted")
	}
}
