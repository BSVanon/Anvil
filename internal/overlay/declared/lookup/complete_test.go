package lookup

import (
	"context"
	"errors"
	"sort"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/overlay/declared"
	"github.com/BSVanon/Anvil/internal/overlay/lookupguard"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	sdklookup "github.com/bsv-blockchain/go-sdk/overlay/lookup"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb"
)

func completeFixture(t *testing.T, d *declared.Declaration, options Options) (*LookupService, *leveldb.DB) {
	t.Helper()
	db, _ := fixtureDB(t)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	return fixtureService(t, db, d, options), db
}

func enumerateFixture(t *testing.T, ctx context.Context, s *LookupService, query string) ([]sdklookup.LookupFormula, int, bool, error) {
	t.Helper()
	all, ok := any(s).(lookupguard.CompleteService)
	require.True(t, ok, "declared lookup does not implement complete enumeration")
	return all.LookupAll(ctx, &sdklookup.LookupQuestion{Service: s.declaration.Service, Query: []byte(query)})
}

func addCompleteFixtureRows(t *testing.T, s *LookupService, objects ...string) []*transaction.Outpoint {
	t.Helper()
	var points []*transaction.Outpoint
	for i, object := range objects {
		tx := fixtureTx(t, object)
		captures, ok, err := s.extractor.Extract(t.Context(), tx, 0)
		require.NoError(t, err)
		require.True(t, ok)
		seconds := int64(i + 1)
		require.NoError(t, s.storeCaptures(tx.TxID(), 0, captures, &seconds))
		points = append(points, &transaction.Outpoint{Txid: *tx.TxID()})
	}
	return points
}

func TestCompleteDeclaredOrders(t *testing.T) {
	d := fixtureDeclaration()
	d.Lookup.Paging.Default = 1
	index := "by_group"
	d.Lookup.Order.Index = &index
	s, _ := completeFixture(t, d, Options{})
	points := addCompleteFixtureRows(t, s,
		`{"tag":"a","group":"c","rank":1}`,
		`{"tag":"a","group":"a","rank":2}`,
		`{"tag":"a","group":"b","rank":3}`,
	)
	require.NoError(t, s.MarkComplete())
	keyOrder := append([]*transaction.Outpoint(nil), points...)
	sort.Slice(keyOrder, func(i, j int) bool { return keyOrder[i].String() < keyOrder[j].String() })
	for _, tc := range []struct {
		order    string
		expected []*transaction.Outpoint
	}{
		{"admitted_asc", points}, {"admitted_desc", []*transaction.Outpoint{points[2], points[1], points[0]}},
		{"index", []*transaction.Outpoint{points[1], points[2], points[0]}}, {"primary_key", keyOrder},
	} {
		t.Run(tc.order, func(t *testing.T) {
			d.Lookup.Order.Mode = tc.order
			got, total, settled, err := enumerateFixture(t, t.Context(), s, `{"tag":"a"}`)
			require.NoError(t, err)
			require.True(t, settled)
			require.Equal(t, len(points), total)
			for i, formula := range got {
				require.Equal(t, tc.expected[i], formula.Outpoint)
			}
		})
	}
}

func TestCompleteDeclaredSnapshotAndCutoff(t *testing.T) {
	d := fixtureDeclaration()
	d.Lookup.HideExpired = &declared.HideExpired{Capture: "expiry"}
	calls := 0
	s, db := completeFixture(t, d, Options{Now: func() time.Time {
		calls++
		return time.Unix(int64(99+calls), 0)
	}})
	points := addCompleteFixtureRows(t, s,
		`{"tag":"a","group":"a","rank":1,"expiry":101}`,
		`{"tag":"a","group":"a","rank":2,"expiry":101}`,
	)
	require.NoError(t, s.MarkComplete())
	s.testCandidateFetched = func() {
		require.NoError(t, db.Delete(s.primaryKey(points[0].Txid, 0), nil))
		require.NoError(t, s.MarkDirty())
	}
	_, total, settled, err := enumerateFixture(t, t.Context(), s, `{"tag":"a"}`)
	require.NoError(t, err)
	require.True(t, settled)
	require.Equal(t, 2, total)
	require.Equal(t, 1, calls)
	_, total, _, err = enumerateFixture(t, t.Context(), s, `{"tag":"a"}`)
	require.NoError(t, err)
	require.Zero(t, total)
}

func TestCompleteDeclaredCorruptionAndMissingBackingRow(t *testing.T) {
	for _, name := range []string{"missing", "decode", "invalid_primary", "pointer", "wrong_record", "empty_eof"} {
		t.Run(name, func(t *testing.T) {
			s, db := completeFixture(t, fixtureDeclaration(), Options{})
			points := addCompleteFixtureRows(t, s, `{"tag":"a","group":"a","rank":1}`)
			primary := s.primaryKey(points[0].Txid, 0)
			encoded, err := db.Get(primary, nil)
			require.NoError(t, err)
			record, ok := decodeRecord(encoded)
			require.True(t, ok)
			tag := record.Indexes[0]
			key := s.secondaryKey(tag.Name, tag.Key, primary)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			query := `{"tag":"a"}`
			switch name {
			case "missing":
				require.NoError(t, db.Delete(primary, nil))
			case "decode":
				require.NoError(t, db.Put(primary, []byte("{secret"), nil))
			case "invalid_primary":
				require.NoError(t, db.Put(append(append([]byte(nil), s.primary...), "bad"...), encoded, nil))
				query = `{}`
			case "pointer":
				require.NoError(t, db.Put(key, []byte("secret"), nil))
			case "wrong_record":
				record.Indexes = nil
				require.NoError(t, db.Put(primary, []byte(`{"captures":[],"indexes":[]}`), nil))
			case "empty_eof":
				query = `{"tag":"missing"}`
				s.now = func() time.Time {
					cancel()
					return time.Unix(100, 0)
				}
			}
			_, total, _, err := enumerateFixture(t, ctx, s, query)
			if name == "missing" {
				require.NoError(t, err)
				require.Zero(t, total)
			} else {
				require.True(t, errors.Is(err, lookupguard.ErrIncomplete), "%v", err)
			}
		})
	}
}

func TestCompleteDeclaredPendingAndRebuilding(t *testing.T) {
	s, db := completeFixture(t, fixtureDeclaration(), Options{})
	points := addCompleteFixtureRows(t, s, `{"tag":"a","group":"a","rank":1}`)
	require.NoError(t, s.MarkComplete())
	_, _, settled, err := enumerateFixture(t, t.Context(), s, `{}`)
	require.NoError(t, err)
	require.True(t, settled)
	require.NoError(t, s.PrepareTransitions(&points[0].Txid, IntentToken{1}, []uint32{0}, nil))
	_, _, settled, err = enumerateFixture(t, t.Context(), s, `{}`)
	require.NoError(t, err)
	require.False(t, settled)
	require.NoError(t, db.Delete(s.pendingKey(points[0]), nil))
	require.NoError(t, db.Delete(s.completeKey, nil))
	_, _, settled, err = enumerateFixture(t, t.Context(), s, `{}`)
	require.NoError(t, err)
	require.False(t, settled)
}

type skippedCompleteReindexSource struct{ SliceIterator }

func (skippedCompleteReindexSource) Skipped() int { return 1 }

func TestCompleteDeclaredRebuildWithOmissions(t *testing.T) {
	for _, name := range []string{"source skipped a row", "stored row did not match", "all rows covered"} {
		t.Run(name, func(t *testing.T) {
			s, _ := completeFixture(t, fixtureDeclaration(), Options{})
			item := ReindexItem{Transaction: fixtureTx(t, `{"tag":"a","group":"a","rank":1}`)}
			var source ReindexIterator = &SliceIterator{Items: []ReindexItem{item}}
			switch name {
			case "source skipped a row":
				source = &skippedCompleteReindexSource{SliceIterator: SliceIterator{Items: []ReindexItem{item}}}
			case "stored row did not match":
				item.Transaction = fixtureTx(t, "malformed")
				source = &SliceIterator{Items: []ReindexItem{item}}
			}
			require.NoError(t, s.Reindex(t.Context(), source))
			_, _, settled, err := enumerateFixture(t, t.Context(), s, `{}`)
			require.NoError(t, err)
			require.Equal(t, name == "all rows covered", settled)
		})
	}
}

func TestCompleteDeclaredAdmittedOutputMustMatchDeclaration(t *testing.T) {
	s, _ := completeFixture(t, fixtureDeclaration(), Options{})
	tx := fixtureTx(t, "invalid stored captures")
	require.Error(t, s.OutputAdmittedByTopic(t.Context(), &engine.OutputAdmittedByTopic{
		Topic: s.declaration.Manager, AtomicBEEF: fixtureBEEF(t, tx),
	}))
}
