package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/handles"
	"github.com/BSVanon/Anvil/internal/spendwatch"
	"github.com/BSVanon/Anvil/internal/txsource"
	p2phash "github.com/libsv/go-p2p/chaincfg/chainhash"
	"github.com/libsv/go-p2p/wire"
	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb"
)

const identityTRevPrefix = "hdl:g00000000:"

func init() {
	identityTLaunchInProcessResolve["RT-19"] = identityTDurableLaunchResolver
	identityTLaunchInProcessResolve["RT-21"] = identityTNodeResolver
}

// Observe the active binding at the real resolver's publication hold. The
// harness independently checks that no provider was called after reopening.
func identityTDurableLaunchResolver(f *identityTResolveFixture) identityTResolveSubject {
	identityTAdmitResolverAdvert(f, f.subject, f.subjectKey.Compressed())
	r := identityTBuildNodeResolver(f, func(deps *handleResolverDeps) {
		before := deps.Hooks.BeforeReturn
		deps.Hooks.BeforeReturn = func(ctx context.Context) error {
			if f.beforeReturn != nil && f.spendDecisionBranch != nil {
				raw, err := f.n.rt.overlayDir.DB().Get(identityTRevKey(f, 1), nil)
				var entry struct {
					Bindings []struct {
						Height uint32       `json:"h"`
						Hash   p2phash.Hash `json:"hash"`
					} `json:"bindings"`
				}
				if err == nil && json.Unmarshal(raw, &entry) == nil {
					for _, binding := range entry.Bindings {
						hash, err := f.n.rt.headerStore.HashAtHeight(binding.Height)
						if err == nil && *hash == binding.Hash {
							f.spendDecisionBranch(hash.String())
							break
						}
					}
				}
			}
			return before(ctx)
		}
	})
	return identityTNodeSubject{t: f.t, resolver: r}
}

func identityTRevKey(f *identityTResolveFixture, slot uint32) []byte {
	return []byte(identityTRevPrefix + "rev:" + identityTPoint(f.funding, slot*2).String())
}

func identityTResolveResultAt(f *identityTResolveFixture, r *handles.Resolver, handle string) handles.Result {
	f.t.Helper()
	got, err := r.Resolve(f.t.Context(), identityTHandleRequest(f.query(handle)))
	require.NoError(f.t, err)
	return got
}

func TestIdentityTD6RT21WarmRestart(t *testing.T) {
	for _, tc := range identityTResolveCases {
		if tc.id == "RT-21" {
			require.NoError(t, identityTRunLaunchCase(t, tc, identityTLaunchProcess, identityTLaunchSlots[tc.id]))
			return
		}
	}
	t.Fatal("RT-21 is missing")
}

func TestIdentityTD6RT22DurableFork(t *testing.T) {
	f := newIdentityTResolveFixture(t, identityTNodeResolver, 1)
	f.admit(1, identityTTarget, identityTDomain, false, false)
	branch, _ := f.mineRevocation(1)
	r := identityTBuildNodeResolver(f, nil)
	require.Equal(t, handles.OutcomeUnavailable, identityTResolveResultAt(f, r, identityTTarget).Outcome)
	_, err := f.n.rt.overlayDir.DB().Get(identityTRevKey(f, 1), nil)
	require.NoError(t, err)
	f.reorg(1, branch)
	for range 2 {
		witness := f.observeSpend(1, branch)
		require.Equal(t, handles.ReasonRevocationUnknown, identityTResolveResultAt(f, r, identityTTarget).Reason)
		require.NoError(t, witness.rechecked())
	}
}

func TestIdentityTD6TipEvidenceAfterRestart(t *testing.T) {
	f := newIdentityTResolveFixture(t, identityTNodeResolver, 1)
	f.admit(1, identityTTarget, identityTDomain, false, false)
	identityTAdmitResolverAdvert(f, f.subject, f.subjectKey.Compressed())
	before := identityTBuildNodeResolver(f, nil)
	require.Equal(t, handles.OutcomeFound, identityTResolveResultAt(f, before, identityTTarget).Outcome)
	_, err := f.n.rt.overlayDir.DB().Get(identityTRevKey(f, 1), nil)
	require.ErrorIs(t, err, leveldb.ErrNotFound)
	f.restart()
	start := len(f.spendCalls())
	require.Equal(t, identityTFound, f.resolve(identityTTarget).outcome)
	require.Len(t, f.spendCalls()[start:], 2)
}

type identityTDurableWatcher struct {
	handles.RevocationWatcher
	calls *atomic.Int32
}

func (w identityTDurableWatcher) CheckDetailed(ctx context.Context, point string) (spendwatch.DetailedResult, error) {
	w.calls.Add(1)
	return w.RevocationWatcher.CheckDetailed(ctx, point)
}

func (w identityTDurableWatcher) CheckDetailedFresh(ctx context.Context, point string) (spendwatch.DetailedResult, error) {
	w.calls.Add(1)
	return w.RevocationWatcher.CheckDetailedFresh(ctx, point)
}

func identityTCountDurableWatcher(deps *handleResolverDeps, calls *atomic.Int32) {
	deps.WrapSpends = func(w handles.RevocationWatcher) handles.RevocationWatcher {
		return identityTDurableWatcher{w, calls}
	}
}

func identityTScriptConfirmed(f *identityTResolveFixture, slot uint32, branch, spender string) {
	f.script(slot, txsource.WhatsOnChain, identityTSpendReply{status: http.StatusOK, at: time.Now(), branch: branch,
		body: map[string]any{"txid": spender, "vin": 0, "status": "confirmed"}})
}

func identityTAppendRevocation(f *identityTResolveFixture, slot uint32, height uint32) {
	f.t.Helper()
	tx := f.revoke(f.t, f.funding, slot)
	prev, err := f.n.rt.headerStore.HashAtHeight(height - 1)
	require.NoError(f.t, err)
	header := identityTHeader(prev, tx, height)
	require.NoError(f.t, f.n.rt.headerStore.AddHeaders(height, []*wire.BlockHeader{header}))
	identityTProveMined(tx, height)
	f.txs[tx.TxID().String()] = tx
	identityTScriptConfirmed(f, slot, header.BlockHash().String(), tx.TxID().String())
}

type identityTRevEntry struct {
	Seq      uint64          `json:"seq"`
	Bindings json.RawMessage `json:"bindings"`
}

func identityTStoredRevocation(f *identityTResolveFixture, slot uint32) identityTRevEntry {
	f.t.Helper()
	raw, err := f.n.rt.overlayDir.DB().Get(identityTRevKey(f, slot), nil)
	require.NoError(f.t, err)
	var entry identityTRevEntry
	require.NoError(f.t, json.Unmarshal(raw, &entry))
	return entry
}

func TestIdentityTD3EvictedWalkAfterRestart(t *testing.T) {
	f := newIdentityTResolveFixture(t, identityTNodeResolver, 2)
	f.admit(1, identityTTarget, identityTDomain, false, false)
	f.admit(2, "new-candidate", identityTDomain, false, false)
	branch, spender := f.mineRevocation(1)
	require.Equal(t, identityTUnavailable, f.resolve(identityTTarget).outcome)
	entry := identityTStoredRevocation(f, 1)
	batch := new(leveldb.Batch)
	// Fill the remaining slots while retaining the real oldest binding.
	for seq := uint64(2); seq <= 20_000; seq++ {
		entry.Seq = seq
		key := fmt.Sprintf("%064x.0", seq)
		body, err := json.Marshal(entry)
		require.NoError(t, err)
		batch.Put([]byte(identityTRevPrefix+"rev:"+key), body)
		batch.Put(fmt.Appendf(nil, identityTRevPrefix+"ord:%016x", seq), []byte(key))
	}
	require.NoError(t, f.n.rt.overlayDir.DB().Write(batch, nil))
	prev, err := f.n.rt.headerStore.HashAtHeight(identityTSpendHeight)
	require.NoError(t, err)
	headers := make([]*wire.BlockHeader, 145)
	for i := range headers {
		headers[i] = identityTHeader(prev, nil, uint32(i+5))
		hash := headers[i].BlockHash()
		prev = &hash
	}
	require.NoError(t, f.n.rt.headerStore.AddHeaders(identityTSpendHeight+1, headers))
	f.restart()
	identityTAppendRevocation(f, 2, identityTSpendHeight+146)
	require.Equal(t, identityTUnavailable, f.resolve("new-candidate").outcome)
	require.EqualValues(t, 20_001, identityTStoredRevocation(f, 2).Seq)
	_, err = f.n.rt.overlayDir.DB().Get(identityTRevKey(f, 1), nil)
	require.ErrorIs(t, err, leveldb.ErrNotFound)
	f.restart()
	identityTScriptConfirmed(f, 1, branch, spender)
	start := len(f.spendCalls())
	require.Equal(t, identityTUnavailable, f.resolve(identityTTarget).outcome)
	require.Len(t, f.spendCalls()[start:], 1, "one walk terminates at the confirming provider")
	require.EqualValues(t, 20_002, identityTStoredRevocation(f, 1).Seq)
}
