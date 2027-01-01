package main

import (
	"encoding/hex"
	"fmt"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/lookups"
	"github.com/BSVanon/Anvil/internal/overlay/overlaytest"
	"github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/util"
)

func TestIdentityBootFPrune(t *testing.T) {
	dir := t.TempDir()
	f, unrelated := newIdentityTFixture(t), newIdentityTFixture(t)
	o1, r := f.tx(t, 91, true), unrelated.tx(t, 92, true)
	replay := func(amount uint64) *transaction.Transaction {
		out := *o1.Outputs[0]
		out.Satoshis = amount
		return overlaytest.SpendingTx(t, &out)
	}
	o2 := replay(2)
	id := identityBootRevelationID(t, o1)
	require.Equal(t, id, identityBootRevelationID(t, o2))
	n := newFaultNode(t, dir, nil, true)
	for _, tx := range []*transaction.Transaction{o1, o2, r} {
		identityTAdmit(t, n, tx)
		assertIdentityPruneHandleRow(t, n.rt.overlayDir.DB(), tx)
	}
	n.close()

	db := openIdentityEvidenceBootDB(t, dir)
	pruneIdentityV3103(t, db, o1, o2, r)
	// The old prune wipes every primary. Re-sync R's primary too so it
	// is live on return, leaving its existing lookup rows byte-for-byte.
	identityTLegacyInsert(t, db, f, identityTLegacyRow{tx: o1, at: 1}, true)
	identityTLegacyInsert(t, db, unrelated, identityTLegacyRow{tx: r, noItem: true}, true)
	require.NoError(t, db.Close())

	n.boot()
	db = n.rt.overlayDir.DB()
	gone := []byte("lk_identity:v2:rgone:" + id)
	tombstone, err := db.Get(gone, nil)
	require.NoError(t, err)
	assertIdentityPruneWithheld(t, db, o1)
	assertIdentityPruneWithheld(t, db, o2)
	fresh := replay(3)
	identityTAdmit(t, n, fresh)
	assertIdentityPruneWithheld(t, db, fresh)
	assertIdentityPruneHandleRow(t, db, r)
	q := unrelated.bySubject(t)
	view := n.view([]faultQuery{q}, nil, identityTTopic)
	require.NoError(t, identityTExpectLookup(t, view, 1, "F-prune", identityTPoint(r, 0).String()))

	n.restart()
	db = n.rt.overlayDir.DB()
	got, err := db.Get(gone, nil)
	require.NoError(t, err)
	require.Equal(t, tombstone, got)
	for _, tx := range []*transaction.Transaction{o1, o2, fresh} {
		assertIdentityPruneWithheld(t, db, tx)
	}
	assertIdentityPruneHandleRow(t, db, r)
}

func TestIdentityBootReviewRepeatingPrune(t *testing.T) {
	for _, secondPrune := range []bool{false, true} {
		t.Run(fmt.Sprint(secondPrune), func(t *testing.T) {
			n := newFaultNode(t, t.TempDir(), nil, false)
			f := newIdentityTFixture(t)
			o1 := f.tx(t, 91, true)
			point := identityTPoint(o1, 0)
			suffix := point.Txid.String() + ":0"
			id := identityBootRevelationID(t, o1)
			identityTAdmit(t, n, o1)

			rollback := func(prune bool) {
				t.Helper()
				n.close()
				db := openIdentityEvidenceBootDB(t, n.dir)
				identityTLegacyInsert(t, db, f, identityTLegacyRow{tx: o1, at: 1}, true)
				if prune {
					pruneIdentityV3103(t, db, o1)
				}
				require.NoError(t, db.Close())
			}
			// Add a second copy so the first rollback leaves an orphan and
			// promotes revocation while retaining O1's live evidence pair.
			out := *o1.Outputs[0]
			out.Satoshis++
			o2 := overlaytest.SpendingTx(t, &out)
			identityTAdmit(t, n, o2)
			n.close()
			db := openIdentityEvidenceBootDB(t, n.dir)
			pruneIdentityV3103(t, db, o1, o2)
			identityTLegacyInsert(t, db, f, identityTLegacyRow{tx: o1, at: 1}, true)
			require.NoError(t, db.Close())
			n.boot()
			db = n.rt.overlayDir.DB()
			assertIdentityPruneWithheld(t, db, o1)
			evidence := map[string][]byte{}
			for _, key := range []string{
				"lk_identity:v2:wth:" + suffix, "lk_identity:v2:rid:" + suffix,
				"lk_identity:v2:rvo:" + id + ":" + suffix, "lk_identity:v2:rgone:" + id,
			} {
				value, err := db.Get([]byte(key), nil)
				require.NoError(t, err)
				evidence[key] = value
			}

			rollback(secondPrune)
			n.boot()
			db = n.rt.overlayDir.DB()
			assertIdentityPruneWithheld(t, db, o1)
			for key, want := range evidence {
				got, err := db.Get([]byte(key), nil)
				require.NoError(t, err)
				require.Equal(t, want, got, key)
			}
			n.beforeOverlay = func(rt *nodeRuntime) {
				rt.runIdentityEvidencePass = func(service *lookups.IdentityLookupService) error {
					n.journal.arm(faultNoFault, -1, nil)
					err := service.RunIdentityEvidencePass(t.Context())
					require.Empty(t, n.journal.disarm(), "second evidence pass writes nothing")
					return err
				}
			}
			n.restart()
			require.True(t, n.rt.identityLookup.IdentityEvidenceReady())
		})
	}
}

// v3.10.3:cmd/anvil/topic_offline.go:38-43 calls DeleteDeclaredNamespaces
// and DeleteTopic. v3.10.3:internal/overlay/storage/topic_delete.go:39-78
// deletes output records and sweeps the six topic families below.
// storage/output_write.go:171-218 deletes the transaction-scoped keys when
// the final output reference goes away. Each fixture tx has one reference.
// tm_identity has no stored size counter or declared namespace generation.
func pruneIdentityV3103(t *testing.T, db *leveldb.DB, txs ...*transaction.Transaction) {
	t.Helper()
	batch := new(leveldb.Batch)
	for _, family := range []string{"dt:", "ovl3:", "cons3:", "topi3:", "mst3:", "appl3:", "prot3:", "pub3:"} {
		iter := db.NewIterator(util.BytesPrefix([]byte(family+identityTTopic+":")), nil)
		for iter.Next() {
			batch.Delete(iter.Key())
		}
		require.NoError(t, iter.Error())
		iter.Release()
	}
	for _, tx := range txs {
		id := tx.TxID().String()
		batch.Delete(fmt.Appendf(nil, "txi3:%s:%s:0", id, identityTTopic))
		for _, family := range []string{"beef3:", "txco3:", "anci3:"} {
			batch.Delete([]byte(family + id))
		}
	}
	hasSize, err := db.Has([]byte("tsz3:"+identityTTopic), nil)
	require.NoError(t, err)
	require.False(t, hasSize)
	require.NoError(t, db.Write(batch, nil))
}

func assertIdentityPruneWithheld(t *testing.T, db *leveldb.DB, tx *transaction.Transaction) {
	t.Helper()
	suffix := tx.TxID().String() + ":0"
	body, err := db.Get([]byte("lk_identity:v2:wth:"+suffix), nil)
	require.NoError(t, err)
	require.JSONEq(t, `{"code":"revelation_revoked"}`, string(body))

	// v3.10.3:internal/overlay/lookups/identity.go:201-212 returns a
	// formula on an item hit and the empty answer on ErrNotFound.
	_, err = db.Get(identityTLegacyItemKey(identityTPoint(tx, 0)), nil)
	require.ErrorIs(t, err, leveldb.ErrNotFound, "legacy Lookup by outpoint")
	iter := db.NewIterator(util.BytesPrefix([]byte("lk_identity:")), nil)
	defer iter.Release()
	for iter.Next() {
		key := string(iter.Key())
		if strings.HasSuffix(key, ":"+suffix) {
			require.True(t, strings.HasPrefix(key, "lk_identity:v2:rid:") || strings.HasPrefix(key, "lk_identity:v2:rvo:") ||
				strings.HasPrefix(key, "lk_identity:v2:wth:"), key)
		}
	}
	require.NoError(t, iter.Error())
}

func assertIdentityPruneHandleRow(t *testing.T, db *leveldb.DB, tx *transaction.Transaction) {
	t.Helper()
	suffix := tx.TxID().String() + ":0"
	iter := db.NewIterator(util.BytesPrefix([]byte("lk_identity:v2:hnd:")), nil)
	defer iter.Release()
	for iter.Next() {
		if strings.HasSuffix(string(iter.Key()), ":"+suffix) {
			return
		}
	}
	require.NoError(t, iter.Error())
	t.Fatalf("missing handle row for %s", suffix)
}

func TestIdentityBootSweepOrder(t *testing.T) {
	dir := t.TempDir()
	n := newFaultNode(t, dir, nil, true)
	n.close()
	f := newIdentityTFixture(t)
	missing := f.tx(t, 93, true)
	db := openIdentityEvidenceBootDB(t, dir)
	row := []byte("lk_identity:key:" + hex.EncodeToString(f.subjectKey.Compressed()) + ":" + missing.TxID().String() + ":0")
	require.NoError(t, db.Put(row, nil, nil))
	require.NoError(t, db.Close())

	n.journal = new(faultJournal)
	n.beforeOverlay = func(rt *nodeRuntime) {
		rt.runIdentityEvidencePass = func(*lookups.IdentityLookupService) error {
			n.journal.arm(faultNoFault, -1, nil)
			return storage.ErrRead
		}
	}
	n.boot()
	require.Zero(t, n.rt.identityLookup.IdentityEvidenceStatus().Examined)
	require.Empty(t, n.journal.disarm(), "no journal writes after the evidence failure")
	_, err := n.rt.overlayDir.DB().Get(row, nil)
	require.NoError(t, err)
	n.beforeOverlay = nil
	n.restart()
	require.Equal(t, 1, n.rt.identityLookup.IdentityEvidenceStatus().Removed)
	_, err = n.rt.overlayDir.DB().Get(row, nil)
	require.ErrorIs(t, err, leveldb.ErrNotFound)
}
