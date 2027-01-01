package main

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/BSVanon/Anvil/internal/overlay/gaspstatus"
	"github.com/BSVanon/Anvil/internal/overlay/lookups"
	"github.com/BSVanon/Anvil/internal/overlay/passlife"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb"
)

func startIdentityTestWorker(t *testing.T, service *lookups.IdentityLookupService, options lookups.IdentityVerifyOptions) func() {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		service.VerifyIdentityIndex(ctx, options)
	}()
	return func() {
		cancel()
		<-done
	}
}

func identityTDoctorIndex(t *testing.T, n *faultNode) map[string]any {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/admin/doctor", nil)
	req.Header.Set("Authorization", "Bearer "+faultOperatorToken)
	w := httptest.NewRecorder()
	n.handler.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code)
	var report struct {
		Results []struct {
			ID     string
			Fields map[string]any
		}
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &report))
	for _, row := range report.Results {
		if row.ID == "overlay.identity_index" {
			for _, field := range []string{"txid", "outpoint", "host", "key"} {
				require.NotContains(t, row.Fields, field)
			}
			return row.Fields
		}
	}
	t.Fatal("doctor omitted overlay.identity_index")
	return nil
}

func identityTVerifyReadFailure(t *testing.T) error {
	f := newIdentityTFixture(t)
	tx, dir := f.tx(t, 87, true), t.TempDir()
	point := identityTPoint(tx, 0)
	identityTLegacyDB(t, dir, f, identityTLegacyRow{tx: tx})
	n := &faultNode{t: t, dir: dir}
	revisionKey := []byte("seq:" + identityTTopic)
	n.beforeOverlay = func(rt *nodeRuntime) {
		rt.runIdentityEvidencePass = func(s *lookups.IdentityLookupService) error {
			require.NoError(t, s.RunIdentityEvidencePass(t.Context()))
			return rt.overlayDir.DB().Put(revisionKey, []byte("unreadable revision"), nil)
		}
	}
	n.start()
	require.NoError(t, n.rt.overlayDir.DB().Delete(revisionKey, nil))
	service := n.rt.identityLookup
	queries := []faultQuery{f.bySubject(t), identityTByPoint(t, point), identityTQuery(t, map[string]any{
		"certifierKey": hex.EncodeToString(f.certifierKey.Compressed()),
	})}
	n.rt.gaspTracker.RecordTopicSuccess(identityTTopic)
	assertGated := func(t *testing.T) {
		for _, response := range n.view(queries, nil).Lookup {
			require.Equal(t, http.StatusServiceUnavailable, response.Status)
			require.Equal(t, "3", response.RetryAfter)
			require.Equal(t, "false", response.Readiness.Get(gaspstatus.TopicSyncDoneHeader))
			require.Equal(t, "false", response.Complete)
		}
		_, err := n.rt.overlayDir.DB().Get([]byte(bootIdentityMarker), nil)
		require.ErrorIs(t, err, leveldb.ErrNotFound)
		require.Zero(t, service.IdentityIndexStatus().Withheld)
	}
	assertGated(t)
	var result error
	synctest.Test(t, func(t *testing.T) {
		reads := 0
		stop := startIdentityTestWorker(t, service, lookups.IdentityVerifyOptions{
			ReadTransaction: func(id *chainhash.Hash) (*transaction.Transaction, error) {
				reads++
				if reads <= 2 {
					return nil, io.ErrUnexpectedEOF
				}
				return n.rt.anvilStore.CompletionTransaction(id)
			},
		})
		defer stop()
		for i, delay := range []time.Duration{time.Minute, 2 * time.Minute, 4 * time.Minute} {
			synctest.Wait()
			require.Equal(t, i, reads)
			status := service.IdentityIndexStatus()
			require.Equal(t, "retrying", status.State)
			require.Equal(t, int(delay/time.Second), status.NextRetrySeconds)
			fields := identityTDoctorIndex(t, n)
			require.Equal(t, "retrying", fields["state"])
			require.EqualValues(t, int(delay/time.Second), fields["next_retry_seconds"])
			if i == 0 {
				require.Positive(t, status.Transient)
			} else {
				require.Equal(t, 1, status.Transient)
			}
			assertGated(t)
			time.Sleep(delay)
		}
		synctest.Wait()
		require.Equal(t, 3, reads)
		require.Equal(t, "ready", service.State(), "%+v, owed=%d", service.IdentityIndexStatus(), n.rt.anvilStore.OwedCount(identityTTopic))
		require.Equal(t, 1, service.IdentityIndexStatus().Rules)
		view := n.view(queries, nil, identityTTopic)
		result = errors.Join(identityTExpectLookup(t, view, len(queries), "RR5", point.String()),
			identityTExpectPage(view, "RR5", point.String()), identityTExpectReady(view, true))
	})
	return result
}

func TestIdentityTRuntimeReadiness(t *testing.T) {
	f := newIdentityTFixture(t)
	tx, dir := f.tx(t, 88, true), t.TempDir()
	point := identityTPoint(tx, 0)
	identityTLegacyDB(t, dir, f, identityTLegacyRow{tx: tx})
	n := newFaultNode(t, dir, nil, true)
	service, store := n.rt.identityLookup, n.rt.anvilStore
	n.rt.gaspTracker.RecordTopicSuccess(identityTTopic)
	queries := []faultQuery{f.bySubject(t), identityTByPoint(t, point)}
	check := func(t *testing.T, state string) {
		t.Helper()
		view := n.view(queries, nil, identityTTopic)
		require.NoError(t, identityTExpectLookup(t, view, len(queries), "RR3", point.String()))
		require.NoError(t, identityTExpectPage(view, "RR3", point.String()))
		ready := state == "ready"
		require.NoError(t, identityTExpectReady(view, ready))
		require.Equal(t, state, service.State())
		if !ready {
			for _, response := range view.Lookup {
				require.Equal(t, "false", response.Complete)
			}
		}
		fields := identityTDoctorIndex(t, n)
		require.Equal(t, state, fields["state"])
		require.EqualValues(t, 1, fields["rules"])
		w := httptest.NewRecorder()
		n.handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/status", nil))
		require.Equal(t, http.StatusOK, w.Code)
		var status struct {
			OverlayHealth struct {
				IdentityIndex json.RawMessage `json:"identity_index"`
			} `json:"overlay_health"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &status))
		want := `{"ready":false}`
		if ready {
			want = `{"ready":true}`
		}
		require.JSONEq(t, want, string(status.OverlayHealth.IdentityIndex))
	}
	check(t, "ready")
	oldClaim := service.BeginIdentityReadinessClaim()
	require.True(t, oldClaim())
	require.NoError(t, store.MarkLookupIndexIncomplete(identityTTopic, ""))
	require.NoError(t, service.MarkDirty())
	check(t, "dirty")

	synctest.Test(t, func(t *testing.T) {
		entered, release, finish := make(chan struct{}), make(chan struct{}), make(chan struct{})
		stop := startIdentityTestWorker(t, service, lookups.IdentityVerifyOptions{
			Backoff: passlife.Backoff{First: time.Second},
			ReadTransaction: func(id *chainhash.Hash) (*transaction.Transaction, error) {
				select {
				case entered <- struct{}{}:
				case <-finish:
					return nil, context.Canceled
				}
				select {
				case <-release:
				case <-finish:
					return nil, context.Canceled
				}
				return store.CompletionTransaction(id)
			},
		})
		defer stop()
		defer close(finish)
		<-entered
		check(t, "verifying")
		require.NoError(t, service.MarkDirty())
		release <- struct{}{}
		<-entered
		check(t, "verifying")
		marked, err := store.LookupIndexIncomplete(identityTTopic, "")
		require.NoError(t, err)
		require.True(t, marked, "a stale pass cleared the previous release's marker")

		// A separate live output with an owed callback must block publication.
		incoming := f.tx(t, 89, true)
		beef, err := transaction.NewBeefFromTransaction(incoming)
		require.NoError(t, err)
		require.NoError(t, store.InsertOutputs(t.Context(), identityTTopic, incoming.TxID(), []uint32{0}, nil, beef, nil))
		release <- struct{}{}
		// The revision change causes a recapture for the held source record.
		<-entered
		release <- struct{}{}
		synctest.Wait()
		require.Equal(t, "retrying", service.State())
		require.False(t, service.IdentityIndexReady())
		marked, err = store.LookupIndexIncomplete(identityTTopic, "")
		require.NoError(t, err)
		require.True(t, marked)
		held := n.view([]faultQuery{identityTByPoint(t, point)}, nil, identityTTopic)
		require.NoError(t, identityTExpectLookup(t, held, 1, "RR3", point.String()))
		require.NoError(t, identityTExpectReady(held, false))
		incomingPoint := identityTPoint(incoming, 0)
		require.NoError(t, identityTExpectPage(held, "RR3", point.String(), incomingPoint.String()))
		require.NoError(t, store.SettleOwed(t.Context(), &overlay.AppliedTransaction{Topic: identityTTopic, Txid: incoming.TxID()}, false))
		time.Sleep(time.Second)
		for range 2 {
			<-entered
			release <- struct{}{}
		}
		synctest.Wait()
		require.False(t, oldClaim())
		require.True(t, service.IdentityIndexReady())
		marked, err = store.LookupIndexIncomplete(identityTTopic, "")
		require.NoError(t, err)
		require.False(t, marked)
		recovered := n.view([]faultQuery{identityTByPoint(t, incomingPoint)}, nil, identityTTopic)
		require.NoError(t, identityTExpectLookup(t, recovered, 1, "RR3", incomingPoint.String()))
		require.NoError(t, identityTExpectReady(recovered, true))
		require.NoError(t, identityTExpectPage(recovered, "RR3", point.String(), incomingPoint.String()))
	})
}

func TestIdentityTRuntimeListenerLifecycle(t *testing.T) {
	n := newFaultNode(t, t.TempDir(), nil, true)
	synctest.Test(t, func(t *testing.T) {
		service := n.rt.identityLookup
		require.NoError(t, service.MarkDirty())
		listening := make(chan struct{})
		n.rt.startIdentityVerification(listening)
		defer n.close()
		synctest.Wait()
		require.Equal(t, "dirty", service.State())
		identityListenerReady(listening)(nil)
		synctest.Wait()
		require.Equal(t, "ready", service.State())
	})
}

func TestIdentityTRuntimeConflictsOnWire(t *testing.T) {
	for _, fault := range []string{"BEEF revision", "spend", "admission"} {
		t.Run(fault, func(t *testing.T) {
			f := newIdentityTFixture(t)
			tx, dir := f.tx(t, 90, true), t.TempDir()
			point := identityTPoint(tx, 0)
			identityTLegacyDB(t, dir, f, identityTLegacyRow{tx: tx})
			n := newFaultNode(t, dir, nil, true)
			service, store := n.rt.identityLookup, n.rt.anvilStore
			n.rt.gaspTracker.RecordTopicSuccess(identityTTopic)
			query := identityTByPoint(t, point)
			before := n.view([]faultQuery{query}, nil, identityTTopic)
			require.NoError(t, identityTExpectLookup(t, before, 1, "RR3", point.String()))
			require.NoError(t, identityTExpectPage(before, "RR3", point.String()))
			require.NoError(t, n.rt.overlayDir.DB().Delete(identityTLegacyItemKey(point), nil))
			require.NoError(t, service.MarkDirty())

			synctest.Test(t, func(t *testing.T) {
				entered, release := make(chan struct{}), make(chan struct{})
				unblock := sync.OnceFunc(func() { close(release) })
				read := sync.OnceFunc(func() {
					close(entered)
					<-release
				})
				stop := startIdentityTestWorker(t, service, lookups.IdentityVerifyOptions{
					ReadTransaction: func(id *chainhash.Hash) (*transaction.Transaction, error) {
						stored, err := store.CompletionTransaction(id)
						if *id == point.Txid {
							read()
						}
						return stored, err
					},
				})
				defer stop()
				defer unblock()
				<-entered
				visible := []string{point.String()}
				selected := visible
				switch fault {
				case "BEEF revision":
					isTxid := true
					tx.MerklePath = transaction.NewMerklePath(800, [][]*transaction.PathElement{{{Hash: &point.Txid, Txid: &isTxid}}})
					beef, err := transaction.NewBeefFromTransaction(tx)
					require.NoError(t, err)
					require.NoError(t, store.UpdateTransactionBEEF(t.Context(), &point.Txid, beef))
				case "spend":
					identityTSpend(t, n, point, true)
					visible, selected = nil, nil
				case "admission":
					incoming := f.tx(t, 91, true)
					identityTAdmit(t, n, incoming)
					incomingPoint := identityTPoint(incoming, 0)
					visible = append(visible, incomingPoint.String())
					query = identityTByPoint(t, incomingPoint)
					selected = []string{incomingPoint.String()}
				}
				unblock()
				synctest.Wait()
				view := n.view([]faultQuery{query}, nil, identityTTopic)
				require.NoError(t, identityTExpectLookup(t, view, 1, "RR3", selected...))
				require.NoError(t, identityTExpectPage(view, "RR3", visible...))
				require.NoError(t, identityTExpectReady(view, true))
			})
		})
	}
}
