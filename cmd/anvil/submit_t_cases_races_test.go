package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/BSVanon/Anvil/internal/nodepost"
	"github.com/BSVanon/Anvil/internal/overlay/overlaytest"
	"github.com/BSVanon/Anvil/internal/overlay/v3engine"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/advertiser"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/gasp"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/stretchr/testify/require"
)

var submitTPaths = []string{"canonical", "legacy", "recorded-gasp", "gasp-fallback", "advertisement", "explicit-advertisement"}

func submitTPathPairs() []string {
	var pairs []string
	for i, first := range submitTPaths {
		for _, second := range submitTPaths[i:] {
			pairs = append(pairs, first+"+"+second)
		}
	}
	return pairs
}

type submitTAdvertiser struct {
	publicationAdvertiser
	tagged overlay.TaggedBEEF
}

func (a submitTAdvertiser) CreateAdvertisements(_ []*advertiser.AdvertisementData) (overlay.TaggedBEEF, error) {
	return a.tagged, nil
}

type submitTRaceResult struct {
	status int
	body   string
	ready  int
	err    error
}

type submitTRacePath func() submitTRaceResult

type submitTGraph interface {
	AppendToGraph(context.Context, *gasp.Node, *transaction.Outpoint) error
	ValidateGraphAnchor(context.Context, *transaction.Outpoint) error
	FinalizeGraph(context.Context, *transaction.Outpoint) error
}

func submitTPrepareGraph(t *testing.T, graph submitTGraph, tx *transaction.Transaction) *transaction.Outpoint {
	t.Helper()
	funding := overlaytest.FundingTx()
	proof := funding.MerklePath.Hex()
	root := identityTPoint(tx, 0)
	for _, node := range []*gasp.Node{
		{GraphID: &root, RawTx: tx.Hex(), OutputIndex: 0},
		{GraphID: &root, RawTx: funding.Hex(), OutputIndex: tx.Inputs[0].SourceTxOutIndex, Proof: &proof},
	} {
		require.NoError(t, graph.AppendToGraph(t.Context(), node, nil))
	}
	require.NoError(t, graph.ValidateGraphAnchor(t.Context(), &root))
	return &root
}

func submitTPath(t *testing.T, n *faultNode, tx *transaction.Transaction, path string) submitTRacePath {
	t.Helper()
	eng := n.rt.v3Eng
	switch path {
	case "canonical", "legacy":
		route := "/submit"
		if path == "legacy" {
			route = "/overlay/submit"
		}
		return func() submitTRaceResult {
			answer := n.submitHTTP(route, tx, submitTX)
			return submitTRaceResult{status: answer.Status, body: string(answer.Body)}
		}
	case "recorded-gasp", "gasp-fallback":
		var graph submitTGraph = engine.NewOverlayGASPStorage(submitTX, eng, nil)
		if path == "recorded-gasp" {
			graph = v3engine.NewGASPStorage(submitTX, eng, nil)
		}
		root := submitTPrepareGraph(t, graph, tx)
		return func() submitTRaceResult { return submitTRaceResult{err: graph.FinalizeGraph(t.Context(), root)} }
	case "advertisement", "advertisement-revocation":
		return func() submitTRaceResult { return submitTRaceResult{err: v3engine.SyncAdvertisements(t.Context(), eng)} }
	case "explicit-advertisement":
		beef, err := tx.AtomicBEEF(false)
		require.NoError(t, err)
		delivery := advertJournalDelivery(eng, nil, nil, n.rt.logger)
		entry := nodepost.Entry{Kind: nodepost.ManualWithdrawal, Intent: &nodepost.Intent{Topics: []string{submitTX}}}
		candidate := nodepost.Candidate{Signed: beef, TxID: tx.TxID().String()}
		return func() submitTRaceResult {
			return submitTRaceResult{err: delivery.Admit(t.Context(), entry, candidate)}
		}
	}
	t.Fatalf("unsupported path %q", path)
	return nil
}

type submitTRaceSlot struct {
	entered  chan struct{}
	released chan struct{}
	done     chan struct{}
	release  func()
	result   submitTRaceResult
}

func submitTRace(t *testing.T, store *faultStorageObserver, point transaction.Outpoint, holdTopics []string, paths ...submitTRacePath) []submitTRaceResult {
	t.Helper()
	slots := make([]submitTRaceSlot, len(paths))
	for i := range slots {
		slot := &slots[i]
		slot.entered, slot.released, slot.done = make(chan struct{}), make(chan struct{}), make(chan struct{})
		slot.release = sync.OnceFunc(func() { close(slot.released) })
	}
	require.Len(t, holdTopics, len(paths))
	selected := make([]atomic.Bool, len(slots))
	store.afterAppliedRead = func(ctx context.Context, pair *overlay.AppliedTransaction, applied bool) error {
		if applied || *pair.Txid != point.Txid {
			return nil
		}
		for i, topic := range holdTopics {
			if pair.Topic == topic && selected[i].CompareAndSwap(false, true) {
				close(slots[i].entered)
				return faultAwait(ctx, slots[i].released)
			}
		}
		return nil
	}
	started := 0
	defer func() {
		for i := range started {
			slots[i].release()
		}
		for i := range started {
			require.NoError(t, faultAwait(t.Context(), slots[i].done))
		}
	}()
	for i, path := range paths {
		slot := &slots[i]
		started++
		go func() {
			defer close(slot.done)
			slot.result = path()
		}()
		require.NoError(t, faultAwait(t.Context(), slot.entered), "path %d failed to pass the applied check", i)
	}
	var results []submitTRaceResult
	for i := range slots {
		slot := &slots[i]
		slot.release()
		require.NoError(t, faultAwait(t.Context(), slot.done), "held path %d did not finish", i)
		results = append(results, slot.result)
	}
	return results
}

type submitTInserts struct {
	mu       sync.Mutex
	writes   map[string]int
	failures []error
}

func submitTCountInserts(n *faultNode, point transaction.Outpoint) (*faultStorageObserver, *submitTInserts) {
	trace := &submitTInserts{writes: make(map[string]int)}
	store := &faultStorageObserver{Storage: n.rt.anvilStore}
	store.afterInsert = func(topic string, txid *chainhash.Hash, err error) {
		if *txid != point.Txid {
			return
		}
		trace.mu.Lock()
		defer trace.mu.Unlock()
		if err != nil {
			trace.failures = append(trace.failures, err)
		} else {
			trace.writes[topic]++
		}
	}
	n.rt.v3Eng.Storage = store
	return store, trace
}

func (trace *submitTInserts) count(topic string) int {
	trace.mu.Lock()
	defer trace.mu.Unlock()
	return trace.writes[topic]
}

func (trace *submitTInserts) requireStorageError(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		return
	}
	trace.mu.Lock()
	defer trace.mu.Unlock()
	for _, failure := range trace.failures {
		if errors.Is(err, failure) {
			return
		}
	}
	t.Fatalf("unexpected boundary error: %v", err)
}

func submitTCheckPath(t *testing.T, result submitTRaceResult) {
	t.Helper()
	require.NoError(t, result.err)
	if result.status != 0 {
		require.Equal(t, http.StatusOK, result.status, "%s", result.body)
		require.True(t, json.Valid([]byte(result.body)))
	}
}

func submitTPathRace(t *testing.T, subject, tracker string) error {
	tx := submitTTx(t, 1600)
	var parent *transaction.Transaction
	first, second, ok := strings.Cut(subject, "+")
	if subject == "wrapped-advertisement-revocation" {
		first, second = "advertisement-revocation", "advertisement-revocation"
		parent = tx
		tx = submitTSpend(parent, submitTOutput(1000, script.OpTRUE))
	} else {
		require.True(t, ok)
	}
	point := identityTPoint(tx, 0)
	run := func(t *testing.T, race bool) (submitTRaceResult, int, int) {
		n, probe := submitTNewFakeNode(t, point, 0, submitTX)
		eng := n.rt.v3Eng
		eng.SLAPTrackers = []string{tracker}
		if first == "advertisement" || second == "advertisement" || parent != nil {
			beef, err := tx.AtomicBEEF(false)
			require.NoError(t, err)
			tagged := overlay.TaggedBEEF{Beef: beef, Topics: []string{submitTX}}
			if parent == nil {
				eng.Advertiser = submitTAdvertiser{tagged: tagged}
			} else {
				_, err := n.submit(t.Context(), parent, []string{submitTX}, engine.SubmitModeHistorical, false, nil)
				require.NoError(t, err)
				require.True(t, n.stored(submitTX, identityTPoint(parent, 0)).Found)
				submitTInstallRevocation(t, eng, parent, tagged)
			}
		}
		store, trace := submitTCountInserts(n, point)
		a, b := submitTPath(t, n, tx, first), submitTPath(t, n, tx, second)
		var winner, loser submitTRaceResult
		if race {
			results := submitTRace(t, store, point, []string{submitTX, submitTX}, a, b)
			winner, loser = results[0], results[1]
		} else {
			winner, loser = a(), b()
		}
		submitTCheckPath(t, winner)
		require.True(t, n.stored(submitTX, point).Found, "winner never admitted output")
		if parent != nil {
			require.False(t, n.stored(submitTX, identityTPoint(parent, 0)).Found, "revocation did not remove the spent output")
		}
		trace.requireStorageError(t, loser.err)
		return loser, trace.count(submitTX), probe.callCount()
	}
	var duplicate submitTRaceResult
	t.Run("clean", func(t *testing.T) {
		var commits, callbacks int
		duplicate, commits, callbacks = run(t, false)
		submitTCheckPath(t, duplicate)
		require.Equal(t, 1, commits)
		require.Equal(t, 1, callbacks)
	})
	loser, commits, callbacks := run(t, true)
	// The pinned GASP fallback reports a storage refusal to its caller.
	// Anvil-owned boundaries must produce their normal duplicate answer.
	mapped := loser.err == nil || second == "gasp-fallback"
	return errors.Join(
		faultCheckRule("ER6", fmt.Sprintf("storage inserts=%d, admission callbacks=%d", commits, callbacks), commits == 1 && callbacks == 1),
		faultCheckRule("ER6", fmt.Sprintf("%s loser response differs from a sequential duplicate: %+v", second, loser),
			mapped && loser.status == duplicate.status && loser.body == duplicate.body),
	)
}

func submitTOverlap(t *testing.T, subject string) error {
	tx := submitTTx(t, 1700)
	point := identityTPoint(tx, 0)
	run := func(t *testing.T, race bool) error {
		n, _ := submitTNewFakeNode(t, point, 0, submitTX, submitTY, submitTZ)
		store, trace := submitTCountInserts(n, point)
		path := func(topics ...string) submitTRacePath {
			return func() submitTRaceResult {
				ready := 0
				steak, err := n.submit(t.Context(), tx, topics, engine.SubmitModeHistorical, true, func(*overlay.Steak) { ready++ })
				body, marshalErr := json.Marshal(steak)
				return submitTRaceResult{body: string(body), ready: ready, err: errors.Join(err, marshalErr)}
			}
		}
		var got []submitTRaceResult
		want := []string{submitTX, submitTY, submitTZ}
		if subject == "repeated-topic" {
			topics := []string{submitTX}
			if race {
				topics = append(topics, submitTX)
			}
			got = []submitTRaceResult{path(topics...)()}
			want = []string{submitTX}
		} else if race {
			got = submitTRace(t, store, point, want, path(submitTX), path(submitTX, submitTY), path(submitTX, submitTY, submitTZ))
		} else {
			got = []submitTRaceResult{path(submitTX)(), path(submitTX, submitTY)(), path(submitTX, submitTY, submitTZ)()}
		}
		var result error
		for i, observed := range got {
			trace.requireStorageError(t, observed.err)
			var steak overlay.Steak
			require.NoError(t, json.Unmarshal([]byte(observed.body), &steak))
			result = errors.Join(result, faultCheckRule("ER6", fmt.Sprintf("request %d result %+v", i, observed),
				observed.err == nil && observed.ready == 1 && faultAdmitted(steak, want[i], 0)))
			for _, earlier := range want[:i] {
				result = errors.Join(result, faultCheckRule("ER6", "loser reported admission for "+earlier, !faultAdmitted(steak, earlier, 0)))
			}
		}
		for _, topic := range want {
			result = errors.Join(result, faultCheckRule("ER6", fmt.Sprintf("%s inserts=%d or output missing", topic, trace.count(topic)),
				trace.count(topic) == 1 && n.stored(topic, point).Found))
		}
		return result
	}
	t.Run("clean", func(t *testing.T) { require.NoError(t, run(t, false)) })
	return run(t, true)
}
