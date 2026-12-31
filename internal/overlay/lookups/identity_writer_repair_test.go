package lookups

import (
	"encoding/binary"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/stretchr/testify/require"
)

func TestIdentityWriterIncompleteReverse(t *testing.T) {
	for _, operation := range []string{"type-change", "protected-replay", "remove", "remove-item-only"} {
		t.Run(operation, func(t *testing.T) {
			w := openIdentityWriter(t, t.TempDir())
			tx, rec := writerCertificate(t, identityHandleType, 20)
			beef, op := writerBEEF(t, tx)
			ctx := t.Context()
			require.NoError(t, w.store.InsertOutputs(ctx, writerIdentityTopic, tx.TxID(), []uint32{0}, nil, beef, nil))
			if operation == "remove-item-only" {
				rec.Fields["big"] = strings.Repeat("x", 4096)
			}
			require.NoError(t, w.write(op, rec, writerRevision(t, w), false))
			reverse := assertIdentityServingSet(t, w, op)
			full := len(reverse.Keys)
			reverse.Keys = slices.DeleteFunc(reverse.Keys, func(key string) bool {
				if operation == "remove-item-only" {
					return key != identityItemPrefix+keySuffix(op)
				}
				return strings.HasPrefix(key, identityHandlePrefix)
			})
			if operation == "remove-item-only" {
				require.Len(t, reverse.Keys, 1)
			} else {
				require.Len(t, reverse.Keys, full-1)
			}
			body, err := json.Marshal(reverse)
			require.NoError(t, err)
			require.NoError(t, w.db.Put([]byte(identityReversePrefix+keySuffix(op)), body, nil))

			switch operation {
			case "type-change":
				rec.CertType = "XgCFdUfxEcI+3xtDjsIuSAjMl5EwzCUjsQc45ds1lC9="
			case "protected-replay":
				marker := "prot3:" + writerIdentityTopic + ":" + keySuffix(op)
				require.NoError(t, w.db.Put([]byte(marker), nil, nil))
				protected, err := w.store.IsOutputProtected(writerIdentityTopic, op)
				require.NoError(t, err)
				require.True(t, protected)
			default:
				require.NoError(t, w.remove(op, nil, writerRevision(t, w), false))
				require.Empty(t, assertIdentityServingSet(t, w, op).Keys)
				return
			}
			require.NoError(t, w.write(op, rec, writerRevision(t, w), false))
			got := assertIdentityServingSet(t, w, op)
			require.ElementsMatch(t, reverse.Keys, got.Keys)
			require.Equal(t, reverse.Gen+1, got.Gen)
		})
	}
}

func TestIdentityWriterReplayRestoresMissingRow(t *testing.T) {
	for _, prefix := range []string{identityHandlePrefix, identityV2Prefix + "att:", identityKeyIndexPrefix} {
		t.Run(prefix, func(t *testing.T) {
			w := openIdentityWriter(t, t.TempDir())
			fault := writerFaultDB(w)
			tx, rec := writerCertificate(t, identityHandleType, 26)
			beef, op := writerBEEF(t, tx)
			require.NoError(t, w.store.InsertOutputs(t.Context(), writerIdentityTopic, tx.TxID(), []uint32{0}, nil, beef, nil))
			write := func() {
				t.Helper()
				require.NoError(t, w.write(op, rec, writerRevision(t, w), false))
			}
			write()
			reverse := assertIdentityServingSet(t, w, op)
			writes := fault.writes
			write()
			require.Equal(t, writes, fault.writes, "intact replay must write nothing")

			i := slices.IndexFunc(reverse.Keys, func(key string) bool { return strings.HasPrefix(key, prefix) })
			require.GreaterOrEqual(t, i, 0, "missing fixture row for %s", prefix)
			require.NoError(t, w.db.Delete([]byte(reverse.Keys[i]), nil))
			write()
			got := assertIdentityServingSet(t, w, op)
			require.Equal(t, reverse.Keys, got.Keys)
			require.Equal(t, reverse.Gen+1, got.Gen)
			require.Equal(t, writes+1, fault.writes)
		})
	}
}

func TestIdentityWriterTombstone(t *testing.T) {
	w := openIdentityWriter(t, t.TempDir())
	fault := writerFaultDB(w)
	op := admitWriterOutput(t, w, 21)
	other := admitWriterOutput(t, w, 22)
	require.NoError(t, w.write(other, identityRecordFixture(), writerRevision(t, w), false))
	want := identityWriterRows(t, w.db)
	require.NoError(t, w.write(op, identityRecordFixture(), writerRevision(t, w), false))
	before := identityWriterRows(t, w.db)
	rev := writerRevision(t, w)
	fault.failBatch = true
	require.ErrorIs(t, w.remove(op, &identityTombstone{At: 123}, rev, false), errIdentityWriterTestIO)
	require.Equal(t, before, identityWriterRows(t, w.db))

	fault.failBatch = false
	writes := fault.writes
	require.NoError(t, w.remove(op, &identityTombstone{At: 123}, rev, false))
	require.Equal(t, writes+1, fault.writes)
	want[identityClockKey] = before[identityClockKey]
	want["lk_identity:gone:"+keySuffix(op)] = `{"at":123}`
	require.Equal(t, want, identityWriterRows(t, w.db))
}

func TestIdentityWriterRequiresLiveOutput(t *testing.T) {
	for _, state := range []storage.OutputState{storage.OutputAbsent, storage.OutputSpent} {
		name := "absent"
		if state == storage.OutputSpent {
			name = "spent"
		}
		t.Run(name, func(t *testing.T) {
			w := openIdentityWriter(t, t.TempDir())
			fault := writerFaultDB(w)
			op := &transaction.Outpoint{Txid: chainhash.Hash{4}}
			if state == storage.OutputSpent {
				op = admitWriterOutput(t, w, 23)
				require.NoError(t, w.store.MarkUTXOsAsSpent(t.Context(), []*transaction.Outpoint{op}, writerIdentityTopic, &chainhash.Hash{5}))
			}
			before := identityWriterRows(t, w.db)
			writes := fault.writes
			var nonLive *identityOutputNotLive
			require.ErrorAs(t, w.write(op, identityRecordFixture(), writerRevision(t, w), false), &nonLive)
			require.Equal(t, state, nonLive.state)
			require.Equal(t, writes, fault.writes)
			require.Zero(t, w.clock.value)
			require.Equal(t, before, identityWriterRows(t, w.db))
		})
	}
}

func TestIdentityWriterSharesClock(t *testing.T) {
	w := openIdentityWriter(t, t.TempDir())
	other, err := newIdentityWriter(w.store, w.db)
	require.NoError(t, err)
	first := admitWriterOutput(t, w, 24)
	second := admitWriterOutput(t, w, 25)
	rev := writerRevision(t, w)
	require.NoError(t, w.write(first, identityRecordFixture(), rev, false))
	before := identityWriterRows(t, w.db)[identityClockKey]
	require.EqualValues(t, 100, binary.BigEndian.Uint64([]byte(before)))
	other.clock.now = func() int64 { return 10 }
	require.NoError(t, other.write(second, identityRecordFixture(), rev, false))
	after := identityWriterRows(t, w.db)[identityClockKey]
	require.EqualValues(t, 101, binary.BigEndian.Uint64([]byte(after)))
	require.Same(t, w, other)
	fromOtherStorage, err := newIdentityWriter(storage.New(w.db), w.db)
	require.NoError(t, err)
	require.Same(t, w, fromOtherStorage)
}
