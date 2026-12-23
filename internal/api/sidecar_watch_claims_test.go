package api

import (
	"net/http"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
)

// The answers of the watch scope depend on the entry's own claims alone: an
// address the operator already watches cannot be told from one nobody does.
func TestWatchScopeAnswersHideOperatorWatches(t *testing.T) {
	srv, watcher := watchServer(t)
	f := newScopedFixture(t, srv, 0)
	probe := f.add(t, "probe", []string{"watch"}, nil)
	watched, free := watchTestAddress(t, 1), watchTestAddress(t, 2)
	require.Equal(t, http.StatusOK, operatorWatchCall(srv, http.MethodPost, watchBody(watched), "operator-token").Code)

	a := f.call(t, probe, http.MethodPost, "/mempool/watch", watchBody(watched))
	b := f.call(t, probe, http.MethodPost, "/mempool/watch", watchBody(free))
	require.Equal(t, http.StatusOK, a.status)
	require.Equal(t, a.status, b.status)
	require.JSONEq(t, `{"added":1,"watching":1}`, a.body)
	require.JSONEq(t, `{"added":1,"watching":2}`, b.body) // the count is the entry's own claims, one per call
	a = f.call(t, probe, http.MethodDelete, "/mempool/watch", watchBody(watched))
	b = f.call(t, probe, http.MethodDelete, "/mempool/watch", watchBody(free))
	require.JSONEq(t, `{"removed":1,"watching":1}`, a.body)
	require.JSONEq(t, `{"removed":1,"watching":0}`, b.body)
	require.True(t, watcher.Has(watched))
	require.False(t, watcher.Has(free))

	// At the cap an operator-watched address and a fresh one are refused alike,
	// and a claimed one is accepted alike.
	var fill []string
	for i := 100; len(fill) < maxSidecarWatchAddresses; i++ {
		fill = append(fill, watchTestAddress(t, i))
	}
	require.Equal(t, http.StatusOK, f.call(t, probe, http.MethodPost, "/mempool/watch", watchBody(fill...)).status)
	a = f.call(t, probe, http.MethodPost, "/mempool/watch", watchBody(watched))
	b = f.call(t, probe, http.MethodPost, "/mempool/watch", watchBody(free))
	require.Equal(t, http.StatusUnprocessableEntity, a.status)
	require.Equal(t, a.status, b.status)
	require.Equal(t, a.body, b.body)
}

// Operator watches are not the entry's claims: they do not take up its cap.
func TestWatchScopeCapCountsOnlyTheEntrysClaims(t *testing.T) {
	srv, watcher := watchServer(t)
	f := newScopedFixture(t, srv, 0)
	caller := f.add(t, "capped", []string{"watch"}, nil)
	for i := 0; i < maxSidecarWatchAddresses+20; i++ {
		require.NoError(t, watcher.Add(watchTestAddress(t, 20000+i)))
	}
	var fill []string
	for i := 0; i < maxSidecarWatchAddresses; i++ {
		fill = append(fill, watchTestAddress(t, i))
	}
	reply := f.call(t, caller, http.MethodPost, "/mempool/watch", watchBody(fill...))
	require.Equal(t, http.StatusOK, reply.status, reply.body)
	reply = f.call(t, caller, http.MethodPost, "/mempool/watch", watchBody(watchTestAddress(t, 9000)))
	require.Equal(t, http.StatusUnprocessableEntity, reply.status)
}

// An operator removal ends the entry's claim: the address is gone, so the
// entry holds nothing, takes no cap room, and has nothing left to remove.
func TestWatchOperatorRemovalEndsEntryClaims(t *testing.T) {
	srv, watcher := watchServer(t)
	f := newScopedFixture(t, srv, 0)
	caller := f.add(t, "claimant", []string{"watch"}, nil)
	var fill []string
	for i := 0; i < maxSidecarWatchAddresses; i++ {
		fill = append(fill, watchTestAddress(t, i))
	}
	require.Equal(t, http.StatusOK, f.call(t, caller, http.MethodPost, "/mempool/watch", watchBody(fill...)).status)
	require.Equal(t, http.StatusOK, operatorWatchCall(srv, http.MethodDelete, watchBody(fill[0]), "operator-token").Code)
	require.False(t, watcher.Has(fill[0]))
	reply := f.call(t, caller, http.MethodPost, "/mempool/watch", watchBody(watchTestAddress(t, 5000)))
	require.Equal(t, http.StatusOK, reply.status, reply.body) // room for one more: the claim ended
	reply = f.call(t, caller, http.MethodDelete, "/mempool/watch", watchBody(fill[0]))
	require.JSONEq(t, `{"removed":0,"watching":100}`, reply.body)
}

// An entry's claims end with the entry: removing it, or taking the watch scope
// away, unwatches what only it claimed, and an entry that later takes the same
// name starts empty.
func TestWatchClaimsEndWithTheEntry(t *testing.T) {
	for _, how := range []string{"remove", "revoke"} {
		t.Run(how, func(t *testing.T) {
			srv, watcher := watchServer(t)
			f := newScopedFixture(t, srv, 0)
			caller := f.add(t, "gone", []string{"watch"}, nil)
			keeper := f.add(t, "keeper", []string{"watch"}, nil)
			solo, operator, shared := watchTestAddress(t, 1), watchTestAddress(t, 2), watchTestAddress(t, 3)
			require.Equal(t, http.StatusOK, operatorWatchCall(srv, http.MethodPost, watchBody(operator), "operator-token").Code)
			require.Equal(t, http.StatusOK, f.call(t, caller, http.MethodPost, "/mempool/watch", watchBody(solo, operator, shared)).status)
			require.Equal(t, http.StatusOK, f.call(t, keeper, http.MethodPost, "/mempool/watch", watchBody(shared)).status)

			if how == "remove" {
				require.NoError(t, f.Remove("gone"))
			} else {
				caller.entry.Scopes = nil
				require.NoError(t, f.Set(caller.entry))
			}
			require.False(t, watcher.Has(solo), "only the entry claimed it")
			require.True(t, watcher.Has(operator), "the operator's own watch stays")
			require.True(t, watcher.Has(shared), "another entry still claims it")

			reborn := caller
			if how == "remove" {
				reborn = f.add(t, "gone", []string{"watch"}, nil)
			} else {
				caller.entry.Scopes = []string{"watch"}
				require.NoError(t, f.Set(caller.entry))
			}
			reply := f.call(t, reborn, http.MethodDelete, "/mempool/watch", watchBody(solo, operator, shared))
			require.JSONEq(t, `{"removed":0,"watching":0}`, reply.body, "the new entry inherits nothing")
			require.True(t, watcher.Has(operator))
			require.True(t, watcher.Has(shared))
		})
	}
}

// A side-car's removal cannot undo an operator's add that overlaps it. The
// operator's POST starts while the side-car's DELETE is mid-removal and waits
// for it; the address ends watched either way.
func TestSidecarRemovalCannotUndoAConcurrentOperatorAdd(t *testing.T) {
	srv, watcher := watchServer(t)
	f := newScopedFixture(t, srv, 0)
	caller := f.add(t, "racer", []string{"watch"}, nil)
	x := watchTestAddress(t, 1)
	require.Equal(t, http.StatusOK, f.call(t, caller, http.MethodPost, "/mempool/watch", watchBody(x)).status)

	reached := make(chan struct{})
	var once sync.Once
	var done sync.WaitGroup
	srv.sidecarWatch.hook = func(stage string) {
		switch stage {
		case "claim-ended": // the side-car holds the lock, its claim gone
			once.Do(func() {
				done.Add(1)
				go func() {
					defer done.Done()
					require.Equal(t, http.StatusOK, operatorWatchCall(srv, http.MethodPost, watchBody(x), "operator-token").Code)
				}()
				<-reached // the operator's add is under way and has not yet changed the watcher
			})
		case "operator-add":
			select {
			case <-reached:
			default:
				close(reached)
			}
		}
	}
	reply := f.call(t, caller, http.MethodDelete, "/mempool/watch", watchBody(x))
	require.Equal(t, http.StatusOK, reply.status, reply.body)
	done.Wait()
	require.True(t, watcher.Has(x), "the operator's add was undone")
}
