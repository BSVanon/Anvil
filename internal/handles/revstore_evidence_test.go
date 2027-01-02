package handles

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"runtime"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/headers"
	"github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/libsv/go-p2p/wire"
	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/opt"
)

func TestRevStoreD2UseTable(t *testing.T) {
	for _, tc := range []struct {
		name, entry, answer string
		kind                revocationKind
		calls               []bool
		want                string
	}{
		{"active_overrides_overflow", "active", "", revocationBlockSpend, nil, "active"},
		{"current_dispute", "here", "", revocationDisputed, nil, "here"},
		{"orphan_to_dispute", "orphan", "unspent", revocationDisputed, []bool{true}, "here"},
		{"orphan_unknown", "orphan", "", revocationUnknown, []bool{true}, "orphan"},
		{"orphan_rebind", "orphan", "spent", revocationBlockSpend, []bool{true}, "added"},
		{"dispute_unknown", "elsewhere", "", revocationDisputed, []bool{true}, "elsewhere"},
		{"dispute_clear", "elsewhere", "unspent", revocationUnspent, []bool{true}, "clear"},
		{"dispute_rebind", "elsewhere", "spent", revocationBlockSpend, []bool{true}, "added"},
		{"cleared_unspent", "clear", "unspent", revocationUnspent, []bool{false}, "clear"},
		{"overflow", "overflow", "unspent", revocationUnknown, nil, "overflow"},
		{"fifth_binding", "full", "spent", revocationBlockSpend, []bool{true}, "overflow"},
		{"miss_block", "", "spent", revocationBlockSpend, []bool{false}, "inserted"},
		{"miss_tip", "", "unspent", revocationUnspent, []bool{false}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, f := revDB(t), newEvidenceFixture(t)
			old := blockEntry(f, 1)
			if tc.entry != "active" {
				f.header.Nonce++
			}
			switch tc.entry {
			case "active":
				old.Dispute, old.Overflow = &revMark{Hash: f.tip.Hash}, true
			case "here":
				old.Dispute = &revMark{Height: f.tip.Height, Hash: f.tip.Hash}
			case "elsewhere":
				old.Dispute = &revMark{Hash: [32]byte{1}}
			case "clear":
				old.Clear = &revMark{Hash: f.tip.Hash}
			case "overflow":
				old.Overflow = true
			case "full":
				for i := range 3 {
					b := old.Bindings[0]
					b.Hash[0] += byte(i + 1)
					old.Bindings = append(old.Bindings, b)
				}
			}
			if tc.entry != "" {
				b := new(leveldb.Batch)
				putRevMeta(b, revMeta{Version: 1})
				seedRev(b, 0, 0, old)
				require.NoError(t, d.Write(b, nil))
			}
			s := openRevTest(t, d)
			switch tc.answer {
			case "spent":
				f.watch.regular, f.watch.fresh = f.spent(), f.spent()
			case "unspent":
				f.watch.regular, f.watch.fresh = f.unspent(), f.unspent()
			}
			fact, _ := revRecheck(t, f, s, 0)
			require.Equal(t, tc.kind, fact.kind)
			require.Equal(t, tc.calls, f.watch.calls)
			e := revRead(t, d, s, 0)
			switch tc.want {
			case "here":
				require.Equal(t, &revMark{Height: f.tip.Height, Hash: f.tip.Hash}, e.Dispute)
			case "clear":
				require.NotNil(t, e.Clear)
				require.Nil(t, e.Dispute)
			case "added":
				require.Equal(t, []spendBinding{fact.block, old.Bindings[0]}, e.Bindings)
				require.Nil(t, e.Dispute)
			case "overflow":
				require.True(t, e.Overflow)
				if tc.entry == "full" {
					require.Equal(t, append([]spendBinding{fact.block}, old.Bindings[:3]...), e.Bindings)
				}
			case "inserted":
				require.Equal(t, []spendBinding{fact.block}, e.Bindings)
			case "":
				require.Zero(t, e.Seq)
			default:
				require.Equal(t, old, e)
			}
		})
	}
}

func TestRevStoreD2Restore(t *testing.T) {
	d, f := revDB(t), newEvidenceFixture(t)
	s := openRevTest(t, d)
	x, xHeader := f.tip, f.header
	p := revSpend(t, f, s, 0)
	f.tip.Hash[0]++
	f.header.Nonce++
	f.tx = transaction.NewTransaction()
	f.tx.LockTime++
	f.tx.MerklePath = &transaction.MerklePath{BlockHeight: 31, Path: [][]*transaction.PathElement{{{Hash: f.tx.TxID()}}}}
	f.header.MerkleRoot = [32]byte(*f.tx.TxID())
	y, yHeader := f.tip, f.header
	failP := false
	f.reader.headers = evidenceHeader(func(h uint32) ([]byte, headers.TipRef, error) {
		if failP && h == 30 {
			return nil, headers.TipRef{}, errors.New("header unreadable")
		}
		header := wire.BlockHeader{}
		switch {
		case h == 30 && f.tip.Hash == x.Hash:
			header = xHeader
		case h == 31 && f.tip.Hash == y.Hash:
			header = yHeader
		}
		var raw bytes.Buffer
		require.NoError(t, header.Serialize(&raw))
		return raw.Bytes(), f.tip, nil
	})
	f.watch.fresh = f.spent()
	q := revSpend(t, f, s, 0)
	require.NotEqual(t, p.block.Spender, q.block.Spender)
	x.Gen.N++
	f.tip, f.header = x, xHeader
	f.watch.regular, f.watch.fresh = f.unspent(), f.unspent()
	got, _ := revRecheck(t, f, s, 0)
	require.Equal(t, p.block, got.block)
	require.Empty(t, f.watch.calls)

	failP = true
	snap, err := d.GetSnapshot()
	require.NoError(t, err)
	defer snap.Release()
	_, reason := f.reader.evidence(t.Context(), revEvidenceSnapshot{Snapshot: snap}, revPoint(0), f.tip, 0, false)
	require.Equal(t, ReasonStoreError, reason)
	require.Empty(t, f.watch.calls)
}

func TestRevStoreD5Crash(t *testing.T) {
	live, durable, f := revDB(t), revDB(t), newEvidenceFixture(t)
	live.beforeWrite = func(b *leveldb.Batch, o *opt.WriteOptions) error {
		if o.Sync {
			return durable.Write(b, o)
		}
		return nil
	}
	s := openRevTest(t, live)
	binding := revSpend(t, f, s, 0)
	restarted := openRevTest(t, durable)
	got, _ := revRecheck(t, f, restarted, 0)
	require.Equal(t, binding.block, got.block)
	require.Empty(t, f.watch.calls)

	f.header.Nonce++
	f.tip.Hash[0]++
	f.watch.fresh = f.unspent()
	got, _ = revRecheck(t, f, s, 0)
	require.Equal(t, revocationDisputed, got.kind)
	require.NotNil(t, revRead(t, live, s, 0).Dispute)
	require.Nil(t, revRead(t, durable, restarted, 0).Dispute)
	got, _ = revRecheck(t, f, restarted, 0)
	require.Equal(t, revocationDisputed, got.kind)
	require.Equal(t, []bool{true}, f.watch.calls)
}

func TestRevStoreD7WriteFailure(t *testing.T) {
	d, f := revDB(t), newEvidenceFixture(t)
	s := openRevTest(t, d)
	d.beforeWrite = func(*leveldb.Batch, *opt.WriteOptions) error { return errors.New("write failed") }
	require.True(t, revSpend(t, f, s, 0).noStore)
	require.True(t, s.suspect.Load())
	d.beforeWrite = func(*leveldb.Batch, *opt.WriteOptions) error {
		t.Error("suspect store retried a write")
		return nil
	}
	for _, cached := range []bool{true, false} {
		f.watch.regular.result.Cached = cached
		fact, walks := revRecheck(t, f, s, 0)
		require.True(t, fact.noStore)
		require.Equal(t, revocationBlockSpend, fact.kind)
		require.Equal(t, []bool{false}, f.watch.calls)
		require.Equal(t, !cached, walks == 1)
	}
	assertRevFallback(t, f, s)
}

type revSnapshotSource struct {
	source snapshotSource
	db     *leveldb.DB
}

func (s revSnapshotSource) GetSnapshot() (DecisionSnapshot, error) {
	view, err := s.source.GetSnapshot()
	if err != nil {
		return nil, err
	}
	snap, err := s.db.GetSnapshot()
	if err != nil {
		view.Release()
		return nil, err
	}
	return revEvidenceSnapshot{DecisionSnapshot: view, Snapshot: snap}, nil
}

func TestRevStoreGateEntrySeq(t *testing.T) {
	f, d := newResolveFixture(t), revDB(t)
	s := openRevTest(t, d)
	op := point(1)
	f.row(2, 3, false, op)
	checks := 0
	f.beforeReturn = func(context.Context) error {
		checks++
		if checks == 1 {
			require.Equal(t, revWritten, s.update(op.String(), blockEntry(f.e, 0), true, f.e.tip, f.e.reader.headers))
		}
		return nil
	}
	cfg := f.config()
	cfg.RevocationStore = s
	cfg.Snapshots = revSnapshotSource{f, d.DB}
	readFocus := cfg.ReadFocus
	cfg.ReadFocus = func(ctx context.Context, snap DecisionSnapshot, topic string, op *transaction.Outpoint, opts storage.FocusOptions) (storage.Focus, error) {
		return readFocus(ctx, snap.(revEvidenceSnapshot).DecisionSnapshot, topic, op, opts)
	}
	var err error
	f.r, err = New(cfg)
	require.NoError(t, err)
	f.resolve(ReasonPeersUnconfirmed)
	require.EqualValues(t, 2, f.decisions.Load())
	require.Equal(t, []bool{false}, f.calls[op.String()])
}

func TestRevStoreBoundedOpen(t *testing.T) {
	d := revDB(t)
	b := new(leveldb.Batch)
	putRevMeta(b, revMeta{Version: 1})
	key := revPoint(1).String()
	b.Put(ordKey(revPrefix(0), 1), []byte(key))
	raw := append([]byte(`{"seq":1,"bindings":[`), bytes.Repeat([]byte("{},"), 65_535)...)
	b.Put([]byte(revPrefix(0)+"rev:"+key), append(raw, "{}]}"...))
	require.NoError(t, d.Write(b, nil))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	s := OpenRevocationStore(ctx, d)
	runtime.ReadMemStats(&after)
	<-s.cleanupDone
	require.Equal(t, revPrefix(1), s.prefix)
	require.False(t, s.cold.Load())
	t.Logf("open allocated %d bytes", after.TotalAlloc-before.TotalAlloc)
	require.Less(t, after.TotalAlloc-before.TotalAlloc, uint64(1<<20))
}

func TestRevStoreEntryLimit(t *testing.T) {
	d, f := revDB(t), newEvidenceFixture(t)
	s := openRevTest(t, d)
	f.reader.store = s
	op := revPoint(1)
	key := []byte(s.prefix + "rev:" + op.String())
	entry := blockEntry(f, 1)
	raw, err := json.Marshal(entry)
	require.NoError(t, err)
	raw = append(raw, bytes.Repeat([]byte(" "), 4096-len(raw))...)
	require.NoError(t, d.Put(key, raw, nil))
	require.Equal(t, entry, revRead(t, d, s, 1))
	require.NoError(t, d.Put(key, append(raw, ' '), nil))
	snap, err := d.GetSnapshot()
	require.NoError(t, err)
	defer snap.Release()
	_, reason := f.reader.evidence(t.Context(), revEvidenceSnapshot{Snapshot: snap}, op, f.tip, time.Second, false)
	require.Equal(t, ReasonStoreError, reason)
	require.Equal(t, revNotStored, s.update(op.String(), entry, false, f.tip, f.reader.headers))
	require.True(t, s.suspect.Load())
	for len(entry.Bindings) < 5 {
		entry.Bindings = append(entry.Bindings, entry.Bindings[0])
	}
	raw, err = json.Marshal(entry)
	require.NoError(t, err)
	require.Less(t, len(raw), 4096)
	require.NoError(t, d.Put(key, raw, nil))
	_, err = readRevEntry(d, s.prefix, op.String())
	require.ErrorIs(t, err, errRevRecord)
}

func TestRevStoreMetaLimit(t *testing.T) {
	d := revDB(t)
	raw := []byte(`{"v":1,"active":0}`)
	raw = append(raw, bytes.Repeat([]byte(" "), 256-len(raw))...)
	require.NoError(t, d.Put([]byte(revMetaKey), raw, nil))
	require.Equal(t, revPrefix(0), openRevTest(t, d).prefix)
	require.NoError(t, d.Put([]byte(revMetaKey), append(raw, ' '), nil))
	require.Equal(t, revPrefix(1), openRevTest(t, d).prefix)
}

func TestRevStoreOrdinalLimit(t *testing.T) {
	d, f := revDB(t), newEvidenceFixture(t)
	f.tip.Height = 175
	s := openRevTest(t, d)
	s.count, s.next = revCap, 2
	key := bytes.Repeat([]byte("x"), 129)
	raw, err := json.Marshal(blockEntry(f, 1))
	require.NoError(t, err)
	require.NoError(t, d.Put(ordKey(s.prefix, 1), key, nil))
	require.NoError(t, d.Put(append([]byte(s.prefix+"rev:"), key...), raw, nil))
	require.Equal(t, revNotStored, s.update(point(2).String(), blockEntry(f, 0), true, f.tip, f.reader.headers))
	require.True(t, s.suspect.Load())
}

func (f *resolveFixture) startRevStore(d *revTestDB, s *RevocationStore) {
	cfg := f.config()
	cfg.RevocationStore = s
	cfg.Snapshots = revSnapshotSource{f, d.DB}
	readFocus := cfg.ReadFocus
	cfg.ReadFocus = func(ctx context.Context, snap DecisionSnapshot, topic string, op *transaction.Outpoint, opts storage.FocusOptions) (storage.Focus, error) {
		return readFocus(ctx, snap.(revEvidenceSnapshot).DecisionSnapshot, topic, op, opts)
	}
	var err error
	f.r, err = New(cfg)
	require.NoError(f.t, err)
}

func TestRevStoreGateAtCapacity(t *testing.T) {
	f, d := newResolveFixture(t), revDB(t)
	f.mined, f.e.tip.Height = true, 175
	b := new(leveldb.Batch)
	putRevMeta(b, revMeta{Version: 1})
	for i := 1; i <= 20_000; i++ {
		seedRev(b, 0, i, blockEntry(f.e, uint64(i)))
	}
	require.NoError(t, d.Write(b, nil))
	s := openRevTest(t, d)
	require.Equal(t, revCap, s.count)
	a := f.row(2, 3, false, revPoint(1))
	spent := f.row(4, 5, false, point(2))
	valid := f.row(6, 7, false, point(3))
	f.answer = func(key string, fresh bool) scriptedWatchAnswer {
		if key == valid {
			return f.e.unspent()
		}
		return f.e.spent()
	}
	f.startRevStore(d, s)
	require.Equal(t, valid, f.resolve("").Binding.RevocationOutpoint)
	require.EqualValues(t, 1, f.decisions.Load())
	require.Empty(t, f.calls[a])
	require.Zero(t, revRead(t, d, s, 1).Seq)
	inserted, err := readRevEntry(d, s.prefix, spent)
	require.NoError(t, err)
	require.EqualValues(t, revCap+1, inserted.Seq)
}

func TestRevStoreGateLostCAS(t *testing.T) {
	f, d := newResolveFixture(t), revDB(t)
	s := openRevTest(t, d)
	f.mined = true
	spent := f.row(2, 3, false, revPoint(1))
	valid := f.row(4, 5, false, point(2))
	f.answer = func(key string, fresh bool) scriptedWatchAnswer {
		if key == valid {
			return f.e.unspent()
		}
		if !fresh {
			// Another writer wins the insert after snap1. The retry must move its orphaned binding.
			orphan := blockEntry(f.e, 0)
			orphan.Bindings[0].Hash[0] ^= 1
			if s.update(spent, orphan, true, f.e.tip, f.e.reader.headers) != revWritten {
				t.Error("competing insert failed")
			}
		}
		return f.e.spent()
	}
	f.startRevStore(d, s)
	require.Equal(t, valid, f.resolve("").Binding.RevocationOutpoint)
	require.EqualValues(t, 2, f.decisions.Load())
	require.Equal(t, []bool{false, true}, f.calls[spent])
	moved := revRead(t, d, s, 1)
	require.EqualValues(t, 2, moved.Seq)
	require.Len(t, moved.Bindings, 2)
}
