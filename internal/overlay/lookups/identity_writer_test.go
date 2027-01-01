package lookups

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"math"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/BSVanon/Anvil/internal/overlay/topics"
	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/util"
)

func openIdentityWriter(t *testing.T, dir string) *identityWriter {
	t.Helper()
	db, err := leveldb.OpenFile(dir, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	w, err := newIdentityWriter(storage.New(db), db)
	require.NoError(t, err)
	w.clock.now = func() int64 { return 100 }
	return w
}

func writerRevision(t *testing.T, w *identityWriter) storage.TopicRevision {
	t.Helper()
	rev, err := w.captureRevision()
	require.NoError(t, err)
	return rev
}

func keySuffix(op *transaction.Outpoint) string {
	return fmt.Sprintf("%s:%d", op.Txid.String(), op.Index)
}

func identityWriterRows(t *testing.T, db *leveldb.DB) map[string]string {
	t.Helper()
	return identityDBRows(t, db, util.BytesPrefix([]byte("lk_identity:")))
}

func identityDBRows(t *testing.T, db *leveldb.DB, keyRange *util.Range) map[string]string {
	t.Helper()
	rows := make(map[string]string)
	it := db.NewIterator(keyRange, nil)
	defer it.Release()
	for it.Next() {
		rows[string(it.Key())] = string(it.Value())
	}
	require.NoError(t, it.Error())
	return rows
}

func assertIdentityServingSet(t *testing.T, w *identityWriter, op *transaction.Outpoint) identityReverse {
	t.Helper()
	suffix := keySuffix(op)
	reverseKey := "lk_identity:v2:rev:" + suffix
	var serving []string
	var reverse identityReverse
	for key, value := range identityWriterRows(t, w.db) {
		switch {
		case key == reverseKey:
			require.NoError(t, json.Unmarshal([]byte(value), &reverse))
			require.Positive(t, reverse.Gen)
		case strings.HasPrefix(key, "lk_identity:v2:rid:"),
			strings.HasPrefix(key, "lk_identity:v2:rvo:"),
			strings.HasPrefix(key, "lk_identity:v2:rgone:"),
			strings.HasPrefix(key, "lk_identity:v2:rpend:"):
		case strings.HasSuffix(key, ":"+suffix):
			serving = append(serving, key)
		}
	}
	require.ElementsMatch(t, serving, reverse.Keys)
	if len(serving) == 0 {
		require.Zero(t, reverse.Gen, "reverse row must be absent")
	}
	return reverse
}

func TestIdentityWriterKeyLifecycle(t *testing.T) {
	w := openIdentityWriter(t, t.TempDir())
	op := admitWriterOutput(t, w, 1)
	suffix := keySuffix(op)
	rec := identityRecordFixture()
	rec.SerialNumber = "AA\nE="
	rec.Fields = map[string]string{"inline": "MiXeD", "large": strings.Repeat("\x00", 900)}
	write := func() {
		t.Helper()
		require.NoError(t, w.write(op, rec, writerRevision(t, w), false))
	}

	write()
	rev := assertIdentityServingSet(t, w, op)
	require.EqualValues(t, 1, rev.Gen)
	order := fmt.Sprintf("%016x:%s", int64(math.MaxInt64-100), suffix)
	side := fmt.Sprintf("lk_identity:v2:big:%x:%s", sha256.Sum256([]byte("large")), suffix)
	require.ElementsMatch(t, []string{
		"lk_identity:item:" + suffix,
		"lk_identity:key:" + rec.IdentityKey + ":" + suffix,
		"lk_identity:crt:" + rec.CertifierKey + ":" + suffix,
		"lk_identity:v2:sub:" + rec.IdentityKey + ":" + order,
		"lk_identity:v2:crt:" + rec.CertifierKey + ":" + order,
		"lk_identity:v2:ord:" + order,
		fmt.Sprintf("lk_identity:v2:ser:%x:%s", sha256.Sum256([]byte(rec.SerialNumber)), order),
		fmt.Sprintf("lk_identity:v2:att:%x:%s", sha256.Sum256([]byte("inline\x00MiXeD")), order),
		fmt.Sprintf("lk_identity:v2:att:%x:%s", sha256.Sum256([]byte("large\x00"+rec.Fields["large"])), order),
		side,
	}, rev.Keys)
	rows := identityWriterRows(t, w.db)
	require.Equal(t, rec.Fields["large"], rows[side])
	require.NotContains(t, rows["lk_identity:item:"+suffix], "\\u0000")

	rec.Fields = map[string]string{"large": "now inline", "fresh": "new"}
	write()
	rev = assertIdentityServingSet(t, w, op)
	require.EqualValues(t, 2, rev.Gen)
	require.Len(t, rev.Keys, 9)
	require.NotContains(t, identityWriterRows(t, w.db), side)
	require.NotContains(t, rev.Keys, fmt.Sprintf("lk_identity:v2:att:%x:%s", sha256.Sum256([]byte("inline\x00MiXeD")), order))
	require.Contains(t, rev.Keys, fmt.Sprintf("lk_identity:v2:att:%x:%s", sha256.Sum256([]byte("fresh\x00new")), order))
	before := identityWriterRows(t, w.db)
	write()
	require.Equal(t, before, identityWriterRows(t, w.db))
	assertIdentityServingSet(t, w, op)

	require.NoError(t, w.remove(op, nil, writerRevision(t, w), false))
	assertIdentityServingSet(t, w, op)
}

func TestIdentityWriterGarbageItemRestart(t *testing.T) {
	dir := t.TempDir()
	w := openIdentityWriter(t, dir)
	op := admitWriterOutput(t, w, 2)
	want := identityWriterRows(t, w.db)
	rec := identityRecordFixture()
	rec.Fields["big"] = strings.Repeat("x", 4096)
	require.NoError(t, w.write(op, rec, writerRevision(t, w), false))
	want[identityClockKey] = identityWriterRows(t, w.db)[identityClockKey]
	reverse := assertIdentityServingSet(t, w, op)
	require.Contains(t, reverse.Keys, fmt.Sprintf("lk_identity:v2:big:%x:%s", sha256.Sum256([]byte("big")), keySuffix(op)))
	require.NoError(t, w.db.Put([]byte("lk_identity:item:"+keySuffix(op)), []byte("garbage"), nil))
	require.NoError(t, w.remove(op, nil, writerRevision(t, w), false))
	assertIdentityServingSet(t, w, op)
	require.NoError(t, w.db.Close())
	w = openIdentityWriter(t, dir)
	assertIdentityServingSet(t, w, op)
	require.Equal(t, want, identityWriterRows(t, w.db))
}

func TestIdentityWriterRebuildsInvalidReverse(t *testing.T) {
	for _, operation := range []string{"write", "remove"} {
		t.Run(operation, func(t *testing.T) {
			w := openIdentityWriter(t, t.TempDir())
			op := admitWriterOutput(t, w, 3)
			suffix := keySuffix(op)
			rec := identityRecordFixture()
			rec.Fields["big"] = strings.Repeat("y", 4096)
			require.NoError(t, w.write(op, rec, writerRevision(t, w), false))
			reverse := assertIdentityServingSet(t, w, op)
			poison := "lk_identity:v2:unknown:" + suffix
			// A valid-looking owned key before the poison must also survive.
			decoy := "lk_identity:v2:ord:0000000000000100:" + suffix
			for _, key := range []string{poison, decoy} {
				require.NoError(t, w.db.Put([]byte(key), []byte("keep"), nil))
			}
			reverse.Keys = append(reverse.Keys, decoy, poison)
			body, err := json.Marshal(reverse)
			require.NoError(t, err)
			require.NoError(t, w.db.Put([]byte("lk_identity:v2:rev:"+suffix), body, nil))

			if operation == "write" {
				rec.Fields = nil
				require.NoError(t, w.write(op, rec, writerRevision(t, w), false))
			} else {
				require.NoError(t, w.remove(op, nil, writerRevision(t, w), false))
			}
			for _, key := range []string{poison, decoy} {
				val, err := w.db.Get([]byte(key), nil)
				require.NoError(t, err, "unreadable reverse list was used")
				require.Equal(t, "keep", string(val))
				require.NoError(t, w.db.Delete([]byte(key), nil))
			}
			got := assertIdentityServingSet(t, w, op)
			if operation == "write" {
				require.EqualValues(t, 2, got.Gen)
				require.Len(t, got.Keys, 7)
			}
		})
	}
}

func TestIdentityWriterLegacyLookup(t *testing.T) {
	w := openIdentityWriter(t, t.TempDir())
	op := admitWriterOutput(t, w, 4)
	rec := identityRecordFixture()
	require.NoError(t, w.write(op, rec, writerRevision(t, w), false))
	legacy, err := NewIdentityLookupService(w.store, w.db)
	require.NoError(t, err)
	require.Same(t, w, legacy.writer)
	require.NoError(t, legacy.RunIdentityEvidencePass(t.Context()))
	for _, query := range []topics.IdentityLookupQuery{
		{IdentityKey: rec.IdentityKey},
		{CertifierKey: rec.CertifierKey},
	} {
		body, err := json.Marshal(query)
		require.NoError(t, err)
		answer, err := legacy.selectIdentity(t.Context(), &lookup.LookupQuestion{Service: topics.IdentityLookupServiceName, Query: body})
		require.NoError(t, err)
		require.Equal(t, lookup.AnswerTypeFormula, answer.Type)
		require.Len(t, answer.Formulas, 1)
		require.Equal(t, op, answer.Formulas[0].Outpoint)
	}
}

func TestIdentityWriterHandleMismatch(t *testing.T) {
	w := openIdentityWriter(t, filepath.Join(t.TempDir(), "one"))
	other := openIdentityWriter(t, filepath.Join(t.TempDir(), "two"))
	_, err := newIdentityWriter(w.store, other.db)
	require.ErrorIs(t, err, errIdentityWriterDatabase)
}

func TestIdentityWriterReverseValidation(t *testing.T) {
	suffix := strings.Repeat("a", 64) + ":4294967295"
	item := "lk_identity:item:" + suffix
	digest := strings.Repeat("b", 64)
	pubkey := "02" + digest
	order := "0000000000000000:" + suffix
	for _, key := range []string{
		"lk_identity:crt:" + pubkey + ":" + suffix,
		"lk_identity:v2:big:" + digest + ":" + suffix,
		"lk_identity:v2:crt:" + pubkey + ":" + order,
		"lk_identity:v2:att:" + digest + ":" + order,
	} {
		body, err := json.Marshal(identityReverse{Keys: []string{item, key}, Gen: 1})
		require.NoError(t, err)
		require.Equal(t, []string{item, key}, decodeIdentityReverse(body, suffix).Keys)
	}
	for _, key := range []string{
		item,
		"lk_identity:item:" + strings.ToUpper(suffix),
		"lk_identity:item:" + strings.Replace(suffix, "4294967295", "4294967296", 1),
		"lk_identity:crt:" + pubkey + ":" + order,
		"lk_identity:v2:crt:" + pubkey + ":" + suffix,
		"lk_identity:v2:crt:" + digest + ":" + order,
		"lk_identity:v2:big:" + digest + ":" + order,
		"lk_identity:v2:att:" + strings.ToUpper(digest) + ":" + order,
		"lk_identity:v2:att:" + digest[:63] + ":" + order,
		"lk_identity:v2:ord:8000000000000000:" + suffix,
		"lk_identity:v2:ord:000000000000000:" + suffix,
		"lk_identity:v2:rev:" + suffix,
		"lk_identity:v2:rid:" + suffix,
		"lk_identity:v2:rvo:" + digest + ":" + suffix,
		"lk_identity:v2:rgone:" + suffix,
		"lk_identity:v2:rpend:" + suffix,
		"lk_identity:gone:" + suffix,
		"lk_identity:v2:gone:" + suffix,
		"lk_identity:clock:" + suffix,
		"lk_identity:v2:wth:" + suffix,
		"lk_identity:v2:nc:" + suffix,
		"lk_identity:v2:uv:" + suffix,
	} {
		body, err := json.Marshal(identityReverse{Keys: []string{item, key}, Gen: 3})
		require.NoError(t, err)
		got := decodeIdentityReverse(body, suffix)
		require.Nil(t, got.Keys, key)
		require.EqualValues(t, 3, got.Gen)
	}
	for _, body := range []string{
		`null`, `{}`, `{"keys":null,"gen":1}`, `{"keys":[],"gen":1}`,
		`{"keys":[null],"gen":1}`, `{"keys":["` + item + `"],"gen":null}`,
		`{"keys":["` + item + `"],"gen":0}`, `{"keys":["` + item + `"],"gen":1,"gen":2}`,
	} {
		require.Nil(t, decodeIdentityReverse([]byte(body), suffix).Keys, body)
	}
}

func TestIdentityWriterRemoveUnionsLegacyRows(t *testing.T) {
	w := openIdentityWriter(t, t.TempDir())
	op := admitWriterOutput(t, w, 9)
	rec := identityRecordFixture()
	require.NoError(t, w.write(op, rec, writerRevision(t, w), false))
	reverse := assertIdentityServingSet(t, w, op)
	keys := reverse.Keys[:0]
	for _, key := range reverse.Keys {
		if !strings.HasPrefix(key, "lk_identity:key:") && !strings.HasPrefix(key, "lk_identity:crt:") {
			keys = append(keys, key)
		}
	}
	reverse.Keys = keys
	body, err := json.Marshal(reverse)
	require.NoError(t, err)
	require.NoError(t, w.db.Put([]byte("lk_identity:v2:rev:"+keySuffix(op)), body, nil))
	require.NoError(t, w.remove(op, nil, writerRevision(t, w), false))
	assertIdentityServingSet(t, w, op)
}
