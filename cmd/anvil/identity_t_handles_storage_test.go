package main

import (
	"context"
	"encoding/hex"
	"fmt"
	"sync/atomic"
	"syscall"
	"testing"

	"github.com/BSVanon/Anvil/internal/handles"
	"github.com/BSVanon/Anvil/internal/overlay/lookups"
	"github.com/BSVanon/Anvil/internal/overlay/overlaytest"
	"github.com/BSVanon/Anvil/internal/overlay/provenance"
	"github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/BSVanon/Anvil/internal/overlay/topics"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb"
)

func TestIdentityResolveC8StoreFaults(t *testing.T) {
	for _, tc := range []struct {
		name string
		want storage.FocusClass
	}{
		{"enumeration", 0}, {"Incomplete", 0}, {"Unreadable", storage.Unreadable}, {"EIO", 0},
		{"missing BEEF", storage.CorruptBEEF}, {"damaged BEEF", storage.CorruptBEEF}, {"TooLarge", storage.TooLarge},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newIdentityTResolveFixture(t, identityTNodeResolver, 2)
			a := f.admit(1, identityTTarget, identityTDomain, false, false)
			require.NoError(t, f.wantFound("RR6", "healthy A", f.resolve(identityTTarget), a))
			b := identityTPoint(identityTAdmitCompetitor(f), 0)
			rt, ctx := f.n.rt, f.t.Context()
			db := rt.overlayDir.DB()
			req := identityTHandleRequest(f.query(identityTTarget))
			public := provenance.WithRequester(ctx, provenance.RequesterPublic)
			healthy, err := rt.identityLookup.ExactHandleCandidates(public, req.Certifier, string(req.Domain), string(req.Handle), handles.MaxCandidateRows)
			require.NoError(t, err)
			require.Len(t, healthy.Rows, 2)
			primary := []byte("ovl3:" + identityTTopic + ":" + bootIdentitySuffix(b))
			original, err := db.Get(primary, nil)
			require.NoError(t, err)
			beef := []byte("beef3:" + b.Txid.String())
			var hit atomic.Bool
			switch tc.name {
			case "enumeration":
				f.candidateReadFault = func(q identityTResolveRequest) error {
					if q.handle == identityTTarget {
						hit.Store(true)
						return syscall.EIO
					}
					return nil
				}
			case "Incomplete", "Unreadable":
				require.NoError(t, db.Put(primary, []byte("{"), nil))
			case "EIO":
				rt.v3Eng.Storage = identityTStorage{Storage: rt.anvilStore, beforeFind: func(op *transaction.Outpoint) error {
					if *op == b {
						hit.Store(true)
						return syscall.EIO
					}
					return nil
				}}
			case "missing BEEF":
				require.NoError(t, db.Delete(beef, nil))
			case "damaged BEEF":
				require.NoError(t, db.Put(beef, []byte{0}, nil))
			case "TooLarge":
				require.NoError(t, db.Put(beef, make([]byte, 1<<20+1), nil))
			}
			resolver := identityTBuildNodeResolver(f, func(deps *handleResolverDeps) {
				wrap := deps.WrapCandidates
				deps.WrapCandidates = func(read handleCandidatesReader) handleCandidatesReader {
					next := wrap(read)
					return func(ctx context.Context, req handles.Request) (handles.CandidateView, error) {
						assert.True(t, provenance.IsPublicRequest(ctx))
						page, err := next(ctx, req)
						if tc.name == "Incomplete" || tc.name == "Unreadable" {
							assert.NoError(t, err)
							assert.True(t, page.Incomplete)
							if tc.name == "Incomplete" {
								hit.Store(true)
							} else {
								// Enumeration already caught the damaged primary. Replay the
								// healthy rows and repair the live DB. Only snap1 is still bad.
								assert.NoError(t, db.Put(primary, original, nil))
								page = handles.CandidateView{}
								for _, row := range healthy.Rows {
									page.Rows = append(page.Rows, handles.CandidateRow(row))
								}
							}
						}
						return page, err
					}
				}
				if tc.want != 0 {
					deps.ReadFocus = func(ctx context.Context, snap storage.FocusView, topic string, op *transaction.Outpoint, opts storage.FocusOptions) (storage.Focus, error) {
						assert.True(t, provenance.IsPublicRequest(ctx))
						assert.True(t, opts.Public)
						focus, err := storage.ReadFocusView(snap, topic, op, opts)
						if *op == b && opts.WithTx {
							assert.NoError(t, err)
							assert.Equal(t, tc.want, focus.Class)
							hit.Store(true)
						}
						return focus, err
					}
				}
			})
			before := len(f.spendCalls())
			got, err := resolver.Resolve(provenance.WithRequester(ctx, provenance.RequesterMember), req)
			require.NoError(t, err)
			require.True(t, hit.Load(), "fault did not reach its intended read")
			require.Equal(t, handles.OutcomeUnavailable, got.Outcome)
			require.Equal(t, handles.ReasonStoreError, got.Reason)
			require.Nil(t, got.Binding)
			require.Len(t, f.spendCalls(), before)
		})
	}
}

func TestIdentityResolveC9PublicCandidates(t *testing.T) {
	t.Run("RT-24", func(t *testing.T) {
		f := newIdentityTResolveFixture(t, identityTLaunchInProcessResolve["RT-24"], 65)
		absent := f.resolve("absent")
		require.Equal(t, identityTUnavailable, absent.outcome)
		require.Equal(t, string(handles.ReasonPeersUnconfirmed), absent.reason)
		require.NoError(t, f.n.rt.anvilStore.InitializeProvenance(t.Context(), true))
		identityTRequireProtectedRows(f, identityTAdmitProtectedRows(f))
		got := f.resolve(identityTTarget)
		require.Equal(t, absent.outcome, got.outcome)
		require.Equal(t, absent.reason, got.reason)
		require.Empty(t, f.spendCalls())
	})
	t.Run("visible overflow", func(t *testing.T) {
		f := newIdentityTResolveFixture(t, identityTNodeResolver, 17)
		for slot := uint32(1); slot <= 17; slot++ {
			f.admit(slot, identityTTarget, identityTDomain, false, false)
		}
		got := f.resolve(identityTTarget)
		require.Equal(t, identityTUnavailable, got.outcome)
		require.Equal(t, string(handles.ReasonCandidateOverflow), got.reason)
		require.Empty(t, f.spendCalls())
	})
}

func TestIdentityResolveC9ProtectedAdverts(t *testing.T) {
	f := newIdentityTResolveFixture(t, nil, 1)
	rt, ctx := f.n.rt, t.Context()
	key := f.subjectKey.Compressed()
	f.admit(1, identityTTarget, identityTDomain, false, false)
	identityTAdmitResolverAdvert(f, f.subject, key)
	require.NoError(t, rt.anvilStore.InitializeProvenance(ctx, true))

	const count = 300
	const topic = topics.MessageBoxTopicName
	lock := identityTResolverAdvertOutput(t, f.subject, key)
	outputs := make([]*transaction.TransactionOutput, count)
	indexes := make([]uint32, count)
	for i := range outputs {
		outputs[i], indexes[i] = lock, uint32(i)
	}
	tx := overlaytest.SpendingTx(t, outputs...)
	beef, err := transaction.NewBeefFromTransaction(tx)
	require.NoError(t, err)
	member := provenance.WithIngress(ctx, provenance.IngressMember)
	require.NoError(t, rt.anvilStore.InsertOutputs(member, topic, tx.TxID(), indexes, nil, beef, nil))

	// As in lookups.TestF3MessageBoxReadBounds, leave stale index rows
	// ahead of the public row. Protection must win before primary decoding.
	db := rt.overlayDir.DB()
	subject := hex.EncodeToString(key)
	batch := new(leveldb.Batch)
	for _, i := range indexes {
		op := identityTPoint(tx, i)
		protected, err := rt.anvilStore.IsOutputProtected(topic, &op)
		require.NoError(t, err)
		require.True(t, protected)
		suffix := bootIdentitySuffix(op)
		index := fmt.Appendf(nil, "lk_messagebox:pub:%s:%020d:%s", subject, i, suffix)
		batch.Put(index, []byte(`{"host":"https://private.example.net"}`))
		if i == 0 {
			batch.Put([]byte("ovl3:"+topic+":"+suffix), []byte("{"))
		}
	}
	require.NoError(t, db.Write(batch, nil))
	view, err := db.GetSnapshot()
	require.NoError(t, err)
	defer view.Release()
	_, err = rt.messageBoxLookup.PublicAdvertsAt(view, subject, 1, 256, count-1)
	require.ErrorIs(t, err, lookups.ErrPublicAdvertIndexInconsistent)
	resolver := identityTBuildNodeResolver(f, nil)
	got, err := resolver.Resolve(ctx, identityTHandleRequest(f.query(identityTTarget)))
	require.NoError(t, err)
	require.Equal(t, handles.OutcomeFound, got.Outcome, "%s", got.Reason)
	require.Equal(t, identityTResolverAdvert, got.Binding.MessageBox)
}
