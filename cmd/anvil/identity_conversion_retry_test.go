package main

import (
	"encoding/hex"
	"fmt"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/BSVanon/Anvil/internal/overlay/lookups"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb"
)

func TestIdentityConversionBootRetry(t *testing.T) {
	for _, mode := range []string{"sweep", "dirty"} {
		t.Run(mode, func(t *testing.T) {
			f := newIdentityTFixture(t)
			tx, dir := f.tx(t, 91, true), t.TempDir()
			point := identityTPoint(tx, 0)
			identityTLegacyDB(t, dir, f, identityTLegacyRow{tx: tx})
			certifier := hex.EncodeToString(f.certifierKey.Compressed())
			stale := fmt.Appendf(nil, "lk_identity:key:%s:%s:%d", certifier, point.Txid.String(), point.Index)
			revision := []byte("seq:" + identityTTopic)
			n := &faultNode{t: t, dir: dir, beforeOverlay: func(rt *nodeRuntime) {
				rt.runIdentityEvidencePass = func(service *lookups.IdentityLookupService) error {
					require.NoError(t, service.RunIdentityEvidencePass(t.Context()))
					db := rt.overlayDir.DB()
					if mode == "sweep" {
						require.NoError(t, db.Put(stale, nil, nil))
					}
					return db.Put(revision, []byte("invalid sequence"), nil)
				}
			}}
			n.start()
			db, service := n.rt.overlayDir.DB(), n.rt.identityLookup
			assertGated := func(t *testing.T, query faultQuery) {
				t.Helper()
				_, err := db.Get([]byte(bootIdentityMarker), nil)
				assert.ErrorIs(t, err, leveldb.ErrNotFound)
				assert.False(t, service.IdentityIndexReady())
				for _, response := range n.view([]faultQuery{query}, nil).Lookup {
					assert.Equal(t, http.StatusServiceUnavailable, response.Status)
					assert.Equal(t, "3", response.RetryAfter)
				}
			}
			assertGated(t, f.bySubject(t))
			require.Positive(t, service.IdentityEvidenceStatus().Transient)
			require.NoError(t, db.Delete(revision, nil))

			synctest.Test(t, func(t *testing.T) {
				reads := 0
				releaseSecond := make(chan struct{}, 1)
				stop := startIdentityTestWorker(t, service, lookups.IdentityVerifyOptions{
					ReadTransaction: func(id *chainhash.Hash) (*transaction.Transaction, error) {
						reads++
						if mode == "sweep" {
							_, err := db.Get(stale, nil)
							assert.ErrorIs(t, err, leveldb.ErrNotFound, "sweep must precede pass B")
						} else {
							switch reads {
							case 1:
								_ = service.MarkDirty()
							case 2:
								<-releaseSecond
							}
						}
						return n.rt.anvilStore.CompletionTransaction(id)
					},
				})
				defer stop()
				defer close(releaseSecond)
				synctest.Wait()
				time.Sleep(time.Minute)
				synctest.Wait()
				if mode == "dirty" {
					require.Equal(t, 2, reads)
					assertGated(t, f.bySubject(t))
					assert.Equal(t, "incomplete", service.IdentityIndexStatus().Outcome)
					releaseSecond <- struct{}{}
					synctest.Wait()
				} else {
					require.Equal(t, 1, reads)
					query := identityTQuery(t, map[string]any{"identityKey": certifier})
					assert.NoError(t, identityTExpectLookup(t, n.view([]faultQuery{query}, nil), 1, "sweep retry"))
					_, err := db.Get(stale, nil)
					assert.ErrorIs(t, err, leveldb.ErrNotFound)
				}
				require.True(t, service.IdentityIndexReady(), "%+v", service.IdentityIndexStatus())
				require.NoError(t, identityTExpectLookup(t, n.view([]faultQuery{f.bySubject(t)}, nil), 1, "retry", point.String()))
			})
		})
	}
}

func TestIdentityConversionBootSelectorMismatch(t *testing.T) {
	f := newIdentityTFixture(t)
	tx, dir := f.tx(t, 92, true), t.TempDir()
	point := identityTPoint(tx, 0)
	identityTLegacyDB(t, dir, f, identityTLegacyRow{tx: tx})
	n := newFaultNode(t, dir, nil, true)
	subject := hex.EncodeToString(f.subjectKey.Compressed())
	certifier := hex.EncodeToString(f.certifierKey.Compressed())
	db := n.rt.overlayDir.DB()
	require.NoError(t, db.Put(fmt.Appendf(nil, "lk_identity:key:%s:%s:%d", certifier, point.Txid.String(), point.Index), nil, nil))
	require.NoError(t, db.Put(fmt.Appendf(nil, "lk_identity:crt:%s:%s:%d", subject, point.Txid.String(), point.Index), nil, nil))
	queries := []faultQuery{
		identityTQuery(t, map[string]any{"identityKey": certifier}),
		identityTQuery(t, map[string]any{"certifierKey": subject}),
		identityTQuery(t, map[string]any{"identityKey": certifier, "certifierKey": certifier}),
		identityTQuery(t, map[string]any{"identityKey": subject, "certifierKey": subject}),
	}
	for i, query := range queries {
		assert.NoError(t, identityTExpectLookup(t, n.view([]faultQuery{query}, nil), 1, "selector mismatch"), "query %d", i)
	}
	require.NoError(t, identityTExpectLookup(t, n.view([]faultQuery{f.bySubject(t)}, nil), 1, "matching selector", point.String()))
}
