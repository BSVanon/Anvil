package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/overlaytest"
	"github.com/BSVanon/Anvil/internal/overlay/provenance"
	anvilstorage "github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/gasp"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/stretchr/testify/require"
)

func identityTGASP(t *testing.T, subject string) error {
	if subject == "serving" {
		return identityTGASPServe(t)
	}
	return identityTGASPPull(t, subject)
}

func identityTGASPServe(t *testing.T) error {
	f := newIdentityTFixture(t)
	goodCert, err := json.Marshal(f.certificate(t, 25, true))
	require.NoError(t, err)
	badCert, err := json.Marshal(f.certificate(t, 26, false))
	require.NoError(t, err)
	batch := overlaytest.SpendingTx(t, f.output(t, badCert))
	// Seed non-identity outputs as additional bad legacy rows. This keeps
	// the good output inside the per-transaction identity candidate bound.
	nonIdentity := &transaction.TransactionOutput{LockingScript: &script.Script{script.OpTRUE}}
	for i := 0; i < engine.DefaultGASPSyncLimit; i++ {
		batch.AddOutput(nonIdentity)
	}
	// Equal scores and a shared txid leave the decimal vout suffix to
	// order these rows (storage/keys.go, topicIndexKey and publicScoreKey).
	indexes := identityTPoints(batch)
	last := slices.MaxFunc(indexes, func(a, b uint32) int {
		return strings.Compare(strconv.FormatUint(uint64(a), 10), strconv.FormatUint(uint64(b), 10))
	})
	batch.Outputs[last] = f.output(t, goodCert)
	goodPoint := identityTPoint(batch, last)
	tailTx := f.tx(t, 31, false)
	tailPoint := identityTPoint(tailTx, 0)
	protected := f.tx(t, 33, true)
	protectedPoint := identityTPoint(protected, 0)
	dir := t.TempDir()
	// Seed protected provenance before inserting the two public rows.
	identityTLegacyDB(t, dir, f, identityTLegacyRow{tx: protected, protected: true, score: 1_700_000_004},
		identityTLegacyRow{tx: batch, indexes: indexes, callbackFailed: true},
		identityTLegacyRow{tx: tailTx, noItem: true, score: 1_700_000_002})
	n := newFaultNode(t, dir, nil, true)
	identityTAwaitPass(n)
	check := func() error {
		view := n.view([]faultQuery{identityTByPoint(t, goodPoint)},
			[]faultWatch{{identityTTopic, goodPoint}, {identityTTopic, tailPoint}, {identityTTopic, protectedPoint}}, identityTTopic)
		require.True(t, view.Stored[0].Found)
		require.True(t, view.Stored[1].Found)
		require.True(t, view.Stored[2].Found && !view.Stored[2].Spent, "protected conforming row must be live locally")
		var page gasp.InitialResponse
		if view.Pages[0].Response.Status == http.StatusOK {
			require.NoError(t, json.Unmarshal(view.Pages[0].Response.Body, &page))
		}
		score := view.Stored[0].Score
		require.Greater(t, view.Stored[1].Score, score+1)
		protectedSince := view.Stored[1].Score + 1
		require.Greater(t, view.Stored[2].Score, protectedSince)
		member := provenance.WithRequester(t.Context(), provenance.RequesterMember)
		memberPage, err := n.rt.v3Eng.Storage.FindUTXOsForTopic(member, identityTTopic, protectedSince, 1, false)
		require.NoError(t, err)
		memberCanRead := len(memberPage) == 1 && memberPage[0].Outpoint == protectedPoint
		after := func(since float64, detail string) error {
			answer := faultRequest(t, n.handler, "/requestSyncResponse",
				fmt.Appendf(nil, `{"version":1,"since":%v,"limit":%d}`, since, engine.DefaultGASPSyncLimit), []string{identityTTopic})
			var page gasp.InitialResponse
			if answer.Status == http.StatusOK {
				require.NoError(t, json.Unmarshal(answer.Body, &page))
			}
			return faultCheckRule("RR3", detail, answer.Status == http.StatusOK && len(page.UTXOList) == 0)
		}
		return errors.Join(identityTExpectLookup(t, view, 1, "RR3", goodPoint.String()),
			identityTExpectPage(view, "RR3", goodPoint.String()),
			faultCheckRule("RR3", "visible GASP item did not carry an advancing score",
				len(page.UTXOList) == 1 && page.UTXOList[0].Score == score && score > 0 && page.Since > score),
			faultCheckRule("RR3", "conforming protected row absent from member storage view", memberCanRead),
			after(protectedSince, "public GASP exposed a conforming protected row"),
			after(page.Since, "served GASP repeated a visible output or exposed the withheld tail"))
	}
	ready := check()
	require.NoError(t, n.rt.identityLookup.MarkDirty())
	return errors.Join(ready, check())
}

type identityTCursorStorage struct {
	*anvilstorage.Storage
	journal    *faultJournal
	attempted  bool
	writeError error
}

func (s *identityTCursorStorage) UpdateLastInteraction(ctx context.Context, host, topic string, since float64) error {
	s.attempted = true
	s.journal.arm(faultFullDisk, 1, nil)
	defer s.journal.disarm()
	s.writeError = s.Storage.UpdateLastInteraction(ctx, host, topic, since)
	return s.writeError
}

func identityTGASPPull(t *testing.T, subject string) error {
	f := newIdentityTFixture(t)
	tx := f.tx(t, 27, false)
	point := identityTPoint(tx, 0)
	funding := overlaytest.FundingTx()
	fundingPoint := identityTPoint(funding, 0)
	proof := funding.MerklePath.Hex()
	network := newFaultNetwork(t)
	var hold atomic.Bool
	var held atomic.Bool
	server := identityTPeer(t, network, func(request gasp.InitialRequest) gasp.InitialResponse {
		answer := gasp.InitialResponse{Since: request.Since}
		if request.Since < 42 {
			answer.UTXOList = []*gasp.Output{{Txid: point.Txid, Score: 42}}
		}
		return answer
	}, map[transaction.Outpoint]*gasp.Node{
		point:        {RawTx: tx.Hex()},
		fundingPoint: {RawTx: funding.Hex(), Proof: &proof},
	}, nil, func(r *http.Request) bool {
		if hold.Load() && r.URL.Path == "/requestForeignGASPNode" {
			held.Store(true)
			return true
		}
		return false
	})
	run := func(t *testing.T, n *faultNode) gaspRunStats {
		t.Helper()
		eng := n.rt.v3Eng
		eng.SyncConfiguration = map[string]engine.SyncConfiguration{identityTTopic: {
			Type: engine.SyncConfigurationPeers, Peers: []string{server.URL}, Concurrency: 1,
		}}
		logger := faultDebugLogger(&n.logs)
		var stats gaspRunStats
		err := syncStandardPeersRun(t.Context(), eng, server.Client(), logger, n.rt.gaspTracker, newGASPSyncBackoff(1, 1), &stats)
		require.NoError(t, err, "standard sync runner")
		return stats
	}
	cursor := func(t *testing.T, n *faultNode) float64 {
		t.Helper()
		got, err := n.rt.v3Eng.Storage.GetLastInteraction(t.Context(), server.URL, identityTTopic)
		require.NoError(t, err)
		return got
	}
	queries := []faultQuery{identityTByPoint(t, point)}
	if subject == "requesting" {
		// Keep an existing live record usable across boot conversion and
		// the refused peer admission. Manager refusal alone precedes 3.0c.
		dir := t.TempDir()
		existing := f.tx(t, 34, true)
		existingPoint := identityTPoint(existing, 0)
		identityTLegacyDB(t, dir, f, identityTLegacyRow{tx: existing, noItem: true})
		n := newFaultNode(t, dir, nil, true)
		identityTAwaitPass(n)
		require.Equal(t, 1, run(t, n).completed)
		require.Positive(t, network.count("gasp-node", tx), "peer did not receive a fetch for the advertised keyring-less transaction")
		view := n.view(queries, []faultWatch{{identityTTopic, point}}, identityTTopic)
		active := n.view([]faultQuery{identityTByPoint(t, existingPoint)}, nil)
		return errors.Join(identityTExpectLookup(t, view, 1, "RR3"),
			faultCheckRule("RR3", "refused output was stored or stalled the standard cursor",
				!view.Stored[0].Found && cursor(t, n) == 42),
			identityTExpectLookup(t, active, 1, "RR3", existingPoint.String()),
			identityTExpectPage(view, "RR3", existingPoint.String()))
	}
	n := newFaultNode(t, t.TempDir(), nil, false)
	identityTAwaitPass(n)
	hold.Store(true)
	transient := run(t, n)
	require.True(t, held.Load(), "node request did not hit the transient peer fault")
	view := n.view(queries, nil)
	result := errors.Join(identityTExpectReady(view, false),
		faultCheckRule("RR4", "standard sync advanced after a transient peer hold", transient.completed == 0 && cursor(t, n) == 0))
	hold.Store(false)
	store := &identityTCursorStorage{Storage: n.rt.anvilStore, journal: n.journal}
	n.rt.v3Eng.Storage = store
	broken := run(t, n)
	require.True(t, store.attempted, "did not attempt to persist standard GASP cursor")
	require.ErrorIs(t, store.writeError, syscall.ENOSPC)
	require.True(t, n.journal.hit)
	view = n.view(queries, nil)
	result = errors.Join(result, identityTExpectReady(view, false),
		faultCheckRule("RR4", "cursor write failure counted as a completed round", broken.completed == 0 && cursor(t, n) == 0))
	n.restart()
	identityTAwaitPass(n)
	clean := run(t, n)
	view = n.view(queries, nil)
	return errors.Join(result, identityTExpectReady(view, true),
		faultCheckRule("RR4", "clean standard round did not complete", clean.completed == 1))
}
