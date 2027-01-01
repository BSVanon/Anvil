package main

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/gaspstatus"
	"github.com/BSVanon/Anvil/internal/overlay/overlaytest"
	anvilstorage "github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/stretchr/testify/require"
)

var identityTLookups = [...]string{"/lookup", "/overlay/query"}

func identityTLookupPoints(t *testing.T, route string, response faultResponse) []string {
	t.Helper()
	var answer struct {
		Type    string
		Outputs []struct {
			Beef        []byte
			OutputIndex uint32
			Txid        string
			Vout        uint32
		}
	}
	require.NoError(t, json.Unmarshal(response.Body, &answer))
	if answer.Type == "freeform" {
		return nil
	}
	require.Equal(t, "output-list", answer.Type, route)
	var points []string
	for _, output := range answer.Outputs {
		if route == "/overlay/query" {
			txid, err := chainhash.NewHashFromHex(output.Txid)
			require.NoError(t, err)
			points = append(points, (transaction.Outpoint{Txid: *txid, Index: output.Vout}).String())
		} else {
			_, txid, err := transaction.NewBeefFromAtomicBytes(output.Beef)
			require.NoError(t, err)
			points = append(points, (transaction.Outpoint{Txid: *txid, Index: output.OutputIndex}).String())
		}
	}
	return points
}

func identityTExpectLookup(t *testing.T, view faultView, queries int, rule string, want ...string) error {
	t.Helper()
	require.Positive(t, queries, "expected lookup query count")
	require.Len(t, view.Lookup, queries*len(identityTLookups), "lookup response count")
	var result error
	for i, response := range view.Lookup {
		route := identityTLookups[i%len(identityTLookups)]
		if response.Status != http.StatusOK {
			result = faultKeepViolation(result, faultCheckRule(rule, fmt.Sprintf("%s returned HTTP %d", route, response.Status), false))
			continue
		}
		got := identityTLookupPoints(t, route, response)
		var answer struct{ Type string }
		require.NoError(t, json.Unmarshal(response.Body, &answer))
		result = faultKeepViolation(result, faultCheckRule(rule,
			fmt.Sprintf("%s returned %s with %d outputs, expected %d ordered outputs", route, answer.Type, len(got), len(want)),
			answer.Type == "output-list" && slices.Equal(got, want)))
	}
	return result
}

func identityTExpectPage(view faultView, rule string, want ...string) error {
	page := view.Pages[0]
	got := slices.Clone(page.Outpoints)
	want = slices.Clone(want)
	slices.Sort(got)
	slices.Sort(want)
	return faultCheckRule(rule, fmt.Sprintf("served GASP page status %d or membership differs", page.Response.Status),
		page.Response.Status == http.StatusOK && slices.Equal(got, want))
}

func identityTExpectReady(view faultView, want bool) error {
	var result error
	for i, response := range view.Lookup {
		route := identityTLookups[i%len(identityTLookups)]
		result = faultKeepViolation(result, faultCheckRule("RR4", route+" readiness differs",
			response.Status == http.StatusOK && response.Readiness.Get(gaspstatus.TopicSyncDoneHeader) == fmt.Sprint(want)))
	}
	return result
}

func identityTAdmit(t *testing.T, n *faultNode, tx *transaction.Transaction) {
	t.Helper()
	admit, err := n.submit(t.Context(), tx, []string{identityTTopic}, engine.SubmitModeHistorical, false, nil)
	require.NoError(t, err)
	require.True(t, faultAdmitted(admit, identityTTopic, 0), "known-good certificate admission")
}

type identityTStorage struct {
	*anvilstorage.Storage
	afterInsert func(context.Context, *chainhash.Hash) error
	beforeFind  func(*transaction.Outpoint) error
}

func (s identityTStorage) InsertOutputs(ctx context.Context, topic string, txid *chainhash.Hash, indexes []uint32, consumed []*transaction.Outpoint, beef *transaction.Beef, ancillary []*chainhash.Hash) error {
	if err := s.Storage.InsertOutputs(ctx, topic, txid, indexes, consumed, beef, ancillary); err != nil {
		return err
	}
	if s.afterInsert != nil {
		return s.afterInsert(ctx, txid)
	}
	return nil
}

func (s identityTStorage) FindOutput(ctx context.Context, point *transaction.Outpoint, topic *string, spent *bool, beef bool) (*engine.Output, error) {
	if s.beforeFind != nil {
		if err := s.beforeFind(point); err != nil {
			return nil, err
		}
	}
	return s.Storage.FindOutput(ctx, point, topic, spent, beef)
}

func identityTSpend(t *testing.T, n *faultNode, point transaction.Outpoint, notify bool) {
	t.Helper()
	eng := n.rt.v3Eng
	require.NoError(t, eng.Storage.MarkUTXOsAsSpent(t.Context(), []*transaction.Outpoint{&point}, identityTTopic, overlaytest.FundingTx().TxID()))
	if notify {
		service, ok := eng.GetLookupService(identityTService)
		require.True(t, ok)
		require.NoError(t, service.OutputSpent(t.Context(), &engine.OutputSpent{Topic: identityTTopic, Outpoint: &point}))
	}
}

func identityTLateAdmission(t *testing.T, _ string) error {
	f := newIdentityTFixture(t)
	tx := f.tx(t, 1, true)
	point := identityTPoint(tx, 0)
	n := newFaultNode(t, t.TempDir(), nil, false)
	eng := n.rt.v3Eng
	entered, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	eng.Storage = identityTStorage{Storage: n.rt.anvilStore, afterInsert: func(ctx context.Context, txid *chainhash.Hash) error {
		if *txid != point.Txid {
			return nil
		}
		close(entered)
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}}
	body, err := tx.AtomicBEEF(false)
	require.NoError(t, err)
	done := make(chan struct{})
	var submitErr error
	go func() {
		defer close(done)
		_, submitErr = eng.Submit(t.Context(), overlay.TaggedBEEF{Beef: body, Topics: []string{identityTTopic}}, engine.SubmitModeHistorical, nil)
	}()
	t.Cleanup(func() {
		unblock()
		<-done
	})
	require.NoError(t, faultAwait(t.Context(), entered), "admission did not reach the storage barrier")
	identityTSpend(t, n, point, true)
	require.True(t, n.stored(identityTTopic, point).Spent)
	unblock()
	require.NoError(t, faultAwait(t.Context(), done), "admission did not finish")
	require.NoError(t, submitErr)
	view := func() error {
		return identityTExpectAbsent(t, n, point, "RR2")
	}
	return errors.Join(view(), identityTAfterRestart(n, view))
}

func identityTAfterRestart(n *faultNode, check func() error) error {
	n.restart()
	identityTAwaitPass(n)
	return check()
}

func identityTAwaitPass(n *faultNode) {
	n.t.Helper()
	// 3.0c wires the current pass's completion signal during boot, before
	// publishing the runtime. It closes the signal after publishing state.
	if n.passDone == nil {
		n.t.Log("identity verify-pass completion signal pending 3.0c")
		return
	}
	require.NoError(n.t, faultAwait(n.t.Context(), n.passDone), "identity verify pass did not finish")
}

func identityTExpectAbsent(t *testing.T, n *faultNode, point transaction.Outpoint, rule string) error {
	t.Helper()
	view := n.view([]faultQuery{identityTByPoint(t, point)}, []faultWatch{{identityTTopic, point}}, identityTTopic)
	return errors.Join(identityTExpectLookup(t, view, 1, rule), identityTExpectPage(view, rule),
		faultCheckRule(rule, "spent engine output returned to live state", !view.Stored[0].Found || view.Stored[0].Spent))
}

func identityTDirty(t *testing.T, _ string) error {
	f := newIdentityTFixture(t)
	tx := f.tx(t, 2, true)
	incoming := f.tx(t, 28, true)
	n := newFaultNode(t, t.TempDir(), nil, false)
	identityTAwaitPass(n)
	identityTAdmit(t, n, tx)
	n.rt.gaspTracker.RecordTopicSuccess(identityTTopic)
	query := []faultQuery{f.bySubject(t)}
	baseline := n.view(query, nil, identityTTopic)
	require.NoError(t, identityTExpectReady(baseline, true), "topic must start ready")
	event, ok := n.rt.v3Eng.GetLookupService(identityTService)
	require.True(t, ok)
	// Commit the new engine output before failing its lookup notification.
	beef, err := transaction.NewBeefFromTransaction(incoming)
	require.NoError(t, err)
	require.NoError(t, n.rt.v3Eng.Storage.InsertOutputs(t.Context(), identityTTopic, incoming.TxID(), []uint32{0}, nil, beef, nil))
	// Isolate the identity index's readiness guard from the submit debt guard.
	require.NoError(t, n.rt.v3Eng.Storage.InsertAppliedTransaction(t.Context(), &overlay.AppliedTransaction{
		Topic: identityTTopic, Txid: incoming.TxID(),
	}))
	body, err := incoming.AtomicBEEF(false)
	require.NoError(t, err)
	faultCheckFullDisk(t, n.journal, func() {
		err = event.OutputAdmittedByTopic(t.Context(), &engine.OutputAdmittedByTopic{Topic: identityTTopic, AtomicBEEF: body})
	})
	require.ErrorIs(t, err, syscall.ENOSPC)
	after := n.view(query, nil, identityTTopic)
	for _, response := range after.Lookup {
		require.Equal(t, "false", response.Complete)
	}
	return errors.Join(identityTExpectReady(after, false), identityTExpectPage(after, "RR4",
		identityTPoint(tx, 0).String(), identityTPoint(incoming, 0).String()))
}

func identityTUnreadablePrimary(t *testing.T, _ string) error {
	f := newIdentityTFixture(t)
	bad, good := f.tx(t, 3, true), f.tx(t, 4, true)
	dir := t.TempDir()
	identityTLegacyDB(t, dir, f,
		identityTLegacyRow{tx: bad, corruptPrimary: true, noItem: true},
		identityTLegacyRow{tx: good, noItem: true})
	n := newFaultNode(t, dir, nil, true)
	identityTAwaitPass(n)
	pGood, pBad := identityTPoint(good, 0), identityTPoint(bad, 0)
	view := n.view([]faultQuery{f.bySubject(t)}, []faultWatch{{identityTTopic, pGood}}, identityTTopic)
	require.True(t, view.Stored[0].Found && !view.Stored[0].Spent, "conforming neighbour must exist at engine boundary")
	badView := n.view([]faultQuery{identityTByPoint(t, pBad)}, nil)
	return errors.Join(identityTExpectLookup(t, view, 1, "RR3", pGood.String()),
		identityTExpectPage(view, "RR6", pGood.String()),
		identityTExpectLookup(t, badView, 1, "RR6"))
}

func identityTUnreadableItem(t *testing.T, _ string) error {
	f := newIdentityTFixture(t)
	good, bad := f.tx(t, 5, true), f.tx(t, 6, false)
	dir := t.TempDir()
	identityTLegacyDB(t, dir, f, identityTLegacyRow{tx: good}, identityTLegacyRow{tx: bad, corruptItem: true})
	n := newFaultNode(t, dir, nil, true)
	identityTAwaitPass(n)
	pGood, pBad := identityTPoint(good, 0), identityTPoint(bad, 0)
	view := n.view([]faultQuery{identityTByPoint(t, pBad)}, []faultWatch{{identityTTopic, pGood}, {identityTTopic, pBad}}, identityTTopic)
	for _, stored := range view.Stored {
		require.True(t, stored.Found && !stored.Spent)
	}
	before := errors.Join(identityTExpectLookup(t, view, 1, "RR6"), identityTExpectPage(view, "RR6", pGood.String()))
	identityTSpend(t, n, pBad, true)
	n.restart()
	identityTAwaitPass(n)
	final := n.view([]faultQuery{f.bySubject(t)}, []faultWatch{{identityTTopic, pBad}}, identityTTopic)
	corrupt := n.view([]faultQuery{identityTByPoint(t, pBad)}, nil)
	require.True(t, final.Stored[0].Spent)
	return errors.Join(before, identityTExpectLookup(t, final, 1, "RR2", pGood.String()),
		identityTExpectLookup(t, corrupt, 1, "RR2"), identityTExpectPage(final, "RR2", pGood.String()))
}

func identityTCorruptBeforeDelete(t *testing.T, _ string) error {
	f := newIdentityTFixture(t)
	tx, live := f.tx(t, 32, true), f.tx(t, 35, true)
	point, livePoint := identityTPoint(tx, 0), identityTPoint(live, 0)
	n := newFaultNode(t, t.TempDir(), nil, true)
	identityTAwaitPass(n)
	identityTAdmit(t, n, tx)
	identityTAdmit(t, n, live)
	queries := []faultQuery{identityTByPoint(t, point)}
	baseline := n.view(queries, nil, identityTTopic)
	require.NoError(t, identityTExpectLookup(t, baseline, 1, "RR2", point.String()), "record must answer before corruption")
	require.NoError(t, identityTExpectPage(baseline, "RR2", point.String(), livePoint.String()), "both records must be served before the spend")
	identityTLegacyCorruptItem(t, n.rt.overlayDir.DB(), point)
	identityTSpend(t, n, point, true)
	require.True(t, n.stored(identityTTopic, point).Spent)

	liveQueries := []faultQuery{f.bySubject(t), identityTByPoint(t, livePoint)}
	check := func() error {
		spent := n.view(queries, nil)
		visible := n.view(liveQueries, nil, identityTTopic)
		return errors.Join(identityTExpectLookup(t, spent, 1, "RR2"),
			identityTExpectLookup(t, visible, len(liveQueries), "RR2", livePoint.String()),
			identityTExpectPage(visible, "RR2", livePoint.String()))
	}
	afterSpend := check()
	// Replaying the original notification must not make the spent record answer.
	body, err := tx.AtomicBEEF(false)
	require.NoError(t, err)
	event, ok := n.rt.v3Eng.GetLookupService(identityTService)
	require.True(t, ok)
	require.NoError(t, event.OutputAdmittedByTopic(t.Context(), &engine.OutputAdmittedByTopic{Topic: identityTTopic, AtomicBEEF: body}))
	return errors.Join(afterSpend, check(), identityTAfterRestart(n, check))
}

func identityTTransientRead(t *testing.T, _ string) error {
	f := newIdentityTFixture(t)
	tx := f.tx(t, 7, true)
	dir := t.TempDir()
	identityTLegacyDB(t, dir, f, identityTLegacyRow{tx: tx})
	point := identityTPoint(tx, 0)
	var armed atomic.Bool
	failed := make(chan struct{})
	readFault := func(got *transaction.Outpoint) error {
		if *got == point && armed.CompareAndSwap(true, false) {
			close(failed)
			return io.ErrUnexpectedEOF
		}
		return nil
	}
	// Install before any test request. 3.0c passes the same fault into the
	// verify-pass storage boundary before starting its worker.
	n := &faultNode{t: t, dir: dir, configure: func(rt *nodeRuntime) {
		rt.v3Eng.Storage = identityTStorage{Storage: rt.anvilStore, beforeFind: readFault}
	}}
	n.start()
	identityTAwaitPass(n)
	before := n.view([]faultQuery{f.bySubject(t)}, nil, identityTTopic)
	require.NoError(t, identityTExpectLookup(t, before, 1, "RR5", point.String()), "conforming lookup before transient")
	armed.Store(true)
	_ = n.lookup("/lookup", identityTByPoint(t, point))
	require.NoError(t, faultAwait(t.Context(), failed), "transient read did not reach the storage fault")
	n.restart()
	identityTAwaitPass(n)
	view := n.view([]faultQuery{f.bySubject(t)}, []faultWatch{{identityTTopic, point}}, identityTTopic)
	return errors.Join(identityTExpectLookup(t, view, 1, "RR5", point.String()),
		identityTExpectPage(view, "RR5", point.String()),
		faultCheckRule("RR5", "transient read lost the stored output", view.Stored[0].Found && !view.Stored[0].Spent))
}

func identityTStaleLegacy(t *testing.T, _ string) error {
	f := newIdentityTFixture(t)
	old := f.tx(t, 8, true)
	newTx := f.tx(t, 9, true)
	dir := t.TempDir()
	identityTLegacyDB(t, dir, f, identityTLegacyRow{tx: old})
	n := newFaultNode(t, dir, nil, true)
	identityTAwaitPass(n)
	oldPoint, newPoint := identityTPoint(old, 0), identityTPoint(newTx, 0)
	identityTSpend(t, n, oldPoint, false)
	identityTAdmit(t, n, newTx)
	n.restart()
	identityTAwaitPass(n)
	query := []faultQuery{f.bySubject(t), identityTQuery(t, map[string]any{"certifierKey": hex.EncodeToString(f.certifierKey.Compressed())})}
	view := n.view(query, []faultWatch{{identityTTopic, oldPoint}, {identityTTopic, newPoint}}, identityTTopic)
	require.True(t, view.Stored[0].Spent)
	require.True(t, view.Stored[1].Found && !view.Stored[1].Spent)
	return errors.Join(identityTExpectLookup(t, view, len(query), "RR2", newPoint.String()), identityTExpectPage(view, "RR2", newPoint.String()))
}
