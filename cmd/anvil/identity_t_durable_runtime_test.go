package main

import (
	"errors"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/handles"
	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/opt"
)

type identityTRevWriter struct {
	handles.RevocationDB
	write func(*leveldb.Batch, *opt.WriteOptions) error
}

func (db identityTRevWriter) Write(b *leveldb.Batch, opts *opt.WriteOptions) error {
	return db.write(b, opts)
}

func TestIdentityTDurableStoreOneOwner(t *testing.T) {
	f := newIdentityTResolveFixture(t, identityTNodeResolver, 2)
	f.admit(1, identityTTarget, identityTDomain, false, false)
	f.admit(2, "other-candidate", identityTDomain, false, false)
	var opens int
	wrap := func(deps *handleResolverDeps) {
		deps.WrapRevocationDB = func(db handles.RevocationDB) handles.RevocationDB {
			opens++
			return db
		}
	}
	first, second := identityTBuildNodeResolver(f, wrap), identityTBuildNodeResolver(f, wrap)
	require.Equal(t, 1, opens)
	f.mineRevocation(1)
	require.Equal(t, handles.OutcomeUnavailable, identityTResolveResultAt(f, first, identityTTarget).Outcome)
	require.EqualValues(t, 1, identityTStoredRevocation(f, 1).Seq)
	identityTAppendRevocation(f, 2, identityTSpendHeight+1)
	require.Equal(t, handles.OutcomeUnavailable, identityTResolveResultAt(f, second, "other-candidate").Outcome)
	require.EqualValues(t, 2, identityTStoredRevocation(f, 2).Seq)
}

func TestIdentityTDurableColdStoreFallback(t *testing.T) {
	f := newIdentityTResolveFixture(t, identityTNodeResolver, 1)
	f.admit(1, identityTTarget, identityTDomain, false, false)
	identityTAdmitResolverAdvert(f, f.subject, f.subjectKey.Compressed())
	require.NoError(t, f.n.rt.overlayDir.DB().Put([]byte("hdl:meta"), []byte(`{"v":1,"active":4294967295}`), nil))
	r := identityTBuildNodeResolver(f, nil)
	start := len(f.spendCalls())
	got := identityTResolveResultAt(f, r, identityTTarget)
	require.Equal(t, handles.OutcomeFound, got.Outcome)
	require.True(t, got.Evidence.NoStore)
	require.EqualValues(t, 2, got.Evidence.Revocation.Agreeing)
	require.Len(t, f.spendCalls()[start:], 2)
}

func TestIdentityTDurableShutdownDrainsCleanup(t *testing.T) {
	f := newIdentityTResolveFixture(t, identityTNodeResolver, 1)
	rt := f.n.rt
	db := rt.overlayDir.DB()
	require.NoError(t, db.Put([]byte("hdl:meta"), []byte(`{"v":1,"active":1,"old":0}`), nil))
	require.NoError(t, db.Put([]byte(identityTRevPrefix+"old"), nil, nil))
	entered, release, stopping, drained, closed := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	written := make(chan error, 1)
	rt.addCleanup(func() { close(drained) })
	identityTBuildNodeResolver(f, func(deps *handleResolverDeps) {
		deps.WrapRevocationDB = func(db handles.RevocationDB) handles.RevocationDB {
			return identityTRevWriter{db, func(b *leveldb.Batch, opts *opt.WriteOptions) error {
				close(entered)
				<-release
				_, err := db.Get([]byte("hdl:meta"), nil)
				if err == nil {
					err = db.Write(b, opts)
				}
				written <- err
				return err
			}}
		}
	})
	rt.addCleanup(func() { close(stopping) })
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("cleanup batch did not start")
	}
	go func() { f.n.close(); close(closed) }()
	t.Cleanup(func() { <-closed })
	<-stopping
	select {
	case <-drained:
		t.Error("shutdown passed cleanup while its batch was blocked")
	case <-time.After(25 * time.Millisecond):
	}
	unblock()
	require.NoError(t, <-written, "cleanup touched a live DB")
	<-closed
	_, err := db.Get([]byte("hdl:meta"), nil)
	require.ErrorIs(t, err, leveldb.ErrClosed)
}

func TestIdentityTD7FailedStoreWrite(t *testing.T) {
	f := newIdentityTResolveFixture(t, identityTNodeResolver, 1)
	f.admit(1, identityTTarget, identityTDomain, false, false)
	branch, spender := f.mineRevocation(1)
	var calls, failures atomic.Int32
	resolver := identityTBuildNodeResolver(f, func(deps *handleResolverDeps) {
		identityTCountDurableWatcher(deps, &calls)
		deps.WrapRevocationDB = func(db handles.RevocationDB) handles.RevocationDB {
			return identityTRevWriter{db, func(b *leveldb.Batch, opts *opt.WriteOptions) error {
				if b.Len() == 1 {
					return db.Write(b, opts) // Initial meta.
				}
				failures.Add(1)
				return errors.New("injected revocation write failure")
			}}
		}
	})
	got := identityTResolveResultAt(f, resolver, identityTTarget)
	require.Equal(t, handles.OutcomeUnavailable, got.Outcome)
	require.True(t, got.Evidence.NoStore)
	require.EqualValues(t, 1, failures.Load())
	for _, cache := range []string{"retained", "empty"} {
		t.Run(cache, func(t *testing.T) {
			walks := 0
			if cache == "empty" {
				walks = 1
				identityTScriptConfirmed(f, 1, branch, spender)
				resolver = identityTBuildNodeResolver(f, func(deps *handleResolverDeps) {
					identityTCountDurableWatcher(deps, &calls)
				})
			}
			start, before := len(f.spendCalls()), calls.Load()
			require.True(t, identityTResolveResultAt(f, resolver, identityTTarget).Evidence.NoStore)
			require.EqualValues(t, 1, calls.Load()-before)
			require.Len(t, f.spendCalls()[start:], walks)
		})
	}
	require.EqualValues(t, 1, failures.Load())
}

func TestIdentityTDurableSharedOverlayReads(t *testing.T) {
	f := newIdentityTResolveFixture(t, identityTNodeResolver, 1)
	tx := f.admit(1, identityTTarget, identityTDomain, false, false)
	query := identityTQuery(t, map[string]any{"certifiers": []string{f.certifierID()}})
	read := func() (faultResponse, faultPage) {
		lookup := f.n.lookup("/overlay/query", query)
		gasp := f.n.view(nil, nil, identityTTopic).Pages[0]
		require.Equal(t, http.StatusOK, lookup.Status)
		require.Equal(t, http.StatusOK, gasp.Response.Status)
		require.ElementsMatch(t, []string{identityTPoint(f.controlTx, 0).String(), identityTPoint(tx, 0).String()},
			identityTLookupPoints(t, "/overlay/query", lookup))
		require.Contains(t, gasp.Outpoints, identityTPoint(tx, 0).String())
		return lookup, gasp
	}
	beforeLookup, beforeGASP := read()
	f.mineRevocation(1)
	require.Equal(t, identityTUnavailable, f.resolve(identityTTarget).outcome)
	require.EqualValues(t, 1, identityTStoredRevocation(f, 1).Seq)
	afterLookup, afterGASP := read()
	require.JSONEq(t, string(beforeLookup.Body), string(afterLookup.Body))
	require.Equal(t, beforeGASP.Outpoints, afterGASP.Outpoints)
	require.JSONEq(t, string(beforeGASP.Response.Body), string(afterGASP.Response.Body))
}
