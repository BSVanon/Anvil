package lookups

import (
	"context"
	"fmt"
	"math"
	"testing"

	"github.com/BSVanon/Anvil/internal/sidecar"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb/iterator"
	"github.com/syndtr/goleveldb/leveldb/opt"
	"github.com/syndtr/goleveldb/leveldb/util"
)

const candidateDomain, candidateHandle = "example.test", "ex-ample"

type handleCountingView struct {
	identitySnapshot
	keys *int
}

func (v handleCountingView) NewIterator(scan *util.Range, opts *opt.ReadOptions) iterator.Iterator {
	return handleCountingIterator{v.identitySnapshot.NewIterator(scan, opts), v.keys}
}

type handleCountingIterator struct {
	iterator.Iterator
	keys *int
}

func (i handleCountingIterator) Next() bool {
	if !i.Iterator.Next() {
		return false
	}
	*i.keys += 1
	return true
}

func candidateFixture(t *testing.T) (IdentityServeFixture, *transaction.Transaction, string) {
	t.Helper()
	f := NewIdentityServeFixture(t)
	require.NoError(t, f.Service.RunIdentityEvidencePass(t.Context()))
	tx, _, certifier := IdentityServeCertificate(t, 18)
	return f, tx, certifier
}

func readCandidateKeys(t *testing.T, f IdentityServeFixture, certifier string) (HandleCandidates, int) {
	t.Helper()
	open := f.Service.snapshot
	defer func() { f.Service.snapshot = open }()
	keys := 0
	f.Service.snapshot = func() (identitySnapshot, error) {
		view, err := open()
		return handleCountingView{view, &keys}, err
	}
	result, err := f.Service.ExactHandleCandidates(t.Context(), certifier, candidateDomain, candidateHandle, 16)
	require.NoError(t, err)
	return result, keys
}

func candidatePrefix(certifier string) string {
	return identityHandlePrefix + identityHandleLookupDigest(certifier, candidateDomain, candidateHandle) + ":"
}

func TestIdentityHandleProtectedAdmissions(t *testing.T) {
	f, tx, certifier := candidateFixture(t)
	for i := uint64(2); i < 67; i++ {
		f.Admit(t, IdentityServeCopy(t, tx, i), true)
	}
	got, keys := readCandidateKeys(t, f, certifier)
	require.Zero(t, keys)
	require.Equal(t, HandleCandidates{}, got)
}

func TestIdentityHandlePrivateCap(t *testing.T) {
	f, tx, certifier := candidateFixture(t)
	public := f.Admit(t, tx, false)
	addPrivate := func(i uint32) {
		op := &transaction.Outpoint{Txid: chainhash.Hash{1}, Index: i}
		suffix := keySuffix(op)
		order, err := identityOrderKey(math.MaxInt64, op)
		require.NoError(t, err)
		putIdentityEventRow(t, f.DB, candidatePrefix(certifier)+string(order), nil)
		putIdentityEventRow(t, f.DB, "ovl3:"+writerIdentityTopic+":"+suffix, []byte("corrupt"))
		putIdentityEventRow(t, f.DB, identityItemPrefix+suffix, []byte("corrupt"))
		if i%2 == 0 {
			f.WithholdMark(t, op, "corrupt")
		} else {
			putIdentityEventRow(t, f.DB, "prot3:"+writerIdentityTopic+":"+suffix, nil)
		}
	}
	for i := uint32(0); i < 1024; i++ {
		addPrivate(i)
	}
	t.Run("skip", func(t *testing.T) {
		got, keys := readCandidateKeys(t, f, certifier)
		require.Equal(t, 1025, keys)
		require.False(t, got.Incomplete)
		require.False(t, got.Overflow)
		require.False(t, got.Truncated)
		require.Len(t, got.Rows, 1)
		require.Equal(t, *public, got.Rows[0].Outpoint)
	})

	addPrivate(1024)
	t.Run("stop", func(t *testing.T) {
		got, keys := readCandidateKeys(t, f, certifier)
		require.Equal(t, 1025, keys)
		require.True(t, got.Incomplete)
		require.False(t, got.Truncated)
		require.Empty(t, got.Rows)
	})
	t.Run("no primary or item reads", func(t *testing.T) {
		for i := uint32(0); i < 2; i++ {
			suffix := keySuffix(&transaction.Outpoint{Txid: chainhash.Hash{1}, Index: i})
			f.FailSnapshotRead(t, "ovl3:"+writerIdentityTopic+":"+suffix)
			f.FailSnapshotRead(t, identityItemPrefix+suffix)
		}
		_, keys := readCandidateKeys(t, f, certifier)
		require.Equal(t, 1025, keys)
	})
}

func TestIdentityHandlePublicHiddenCap(t *testing.T) {
	f, tx, certifier := candidateFixture(t)
	public := f.Admit(t, tx, false)
	withdraw := func(i uint64) {
		op := f.Admit(t, IdentityServeCopy(t, tx, i), false)
		putIdentityEventRow(t, f.DB, identityTombstonePrefix+keySuffix(op), []byte(`{"at":1}`))
	}
	for i := uint64(2); i <= 257; i++ {
		withdraw(i)
	}
	got, keys := readCandidateKeys(t, f, certifier)
	require.Equal(t, 257, keys)
	require.False(t, got.Incomplete)
	require.False(t, got.Truncated)
	require.Len(t, got.Rows, 1)
	require.Equal(t, *public, got.Rows[0].Outpoint)

	withdraw(258)
	got, keys = readCandidateKeys(t, f, certifier)
	require.Equal(t, 257, keys)
	require.Empty(t, got.Rows)
	require.False(t, got.Incomplete)
	require.False(t, got.Overflow)
	require.True(t, got.Truncated)
}

func TestIdentityHandleIncompleteCap(t *testing.T) {
	f, tx, certifier := candidateFixture(t)
	public := f.Admit(t, tx, false)
	prefix := candidatePrefix(certifier)
	for i := 0; i < 64; i++ {
		putIdentityEventRow(t, f.DB, fmt.Sprintf("%s!%02d", prefix, i), nil)
	}
	got, keys := readCandidateKeys(t, f, certifier)
	require.Equal(t, 65, keys)
	require.True(t, got.Incomplete)
	require.Len(t, got.Rows, 1)
	require.Equal(t, *public, got.Rows[0].Outpoint)

	putIdentityEventRow(t, f.DB, prefix+"!64", nil)
	got, keys = readCandidateKeys(t, f, certifier)
	require.Equal(t, 65, keys)
	require.True(t, got.Incomplete)
	require.Empty(t, got.Rows)
}

func TestIdentityHandleVisibleCap(t *testing.T) {
	f, tx, certifier := candidateFixture(t)
	oldest := f.Admit(t, tx, false)
	var newest *transaction.Outpoint
	for i := uint64(2); i <= 17; i++ {
		newest = f.Admit(t, IdentityServeCopy(t, tx, i), false)
	}
	got, keys := readCandidateKeys(t, f, certifier)
	require.Equal(t, 17, keys)
	require.False(t, got.Incomplete)
	require.True(t, got.Overflow)
	require.Len(t, got.Rows, 16)
	require.Equal(t, *newest, got.Rows[0].Outpoint)
	for i, row := range got.Rows {
		require.NotEqual(t, *oldest, row.Outpoint)
		if i > 0 {
			require.Greater(t, got.Rows[i-1].AdmittedAt, row.AdmittedAt)
		}
	}
}

func TestIdentityHandleSpentSkipsItem(t *testing.T) {
	f, tx, certifier := candidateFixture(t)
	spent := f.Admit(t, tx, false)
	require.NoError(t, f.Store.MarkUTXOsAsSpent(t.Context(), []*transaction.Outpoint{spent}, writerIdentityTopic, &chainhash.Hash{7}))
	itemKey := identityItemPrefix + keySuffix(spent)
	putIdentityEventRow(t, f.DB, itemKey, []byte("corrupt"))
	f.FailSnapshotRead(t, itemKey)
	got, keys := readCandidateKeys(t, f, certifier)
	require.Equal(t, 1, keys)
	require.Equal(t, HandleCandidates{}, got)
}

func TestIdentityExactHandleCandidatesAt(t *testing.T) {
	f, tx, certifier := candidateFixture(t)
	public := f.Admit(t, tx, false)
	view, err := f.DB.GetSnapshot()
	require.NoError(t, err)
	defer view.Release()
	f.Withhold(t, public)
	f.Service.snapshot = func() (identitySnapshot, error) {
		t.Fatal("unexpected snapshot open")
		return nil, nil
	}
	read := func(ctx context.Context) (HandleCandidates, error) {
		return f.Service.ExactHandleCandidatesAt(ctx, view, certifier, candidateDomain, candidateHandle, 16)
	}
	got, err := read(t.Context())
	require.NoError(t, err)
	require.Len(t, got.Rows, 1)
	require.Equal(t, *public, got.Rows[0].Outpoint)

	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = read(canceled)
	require.ErrorIs(t, err, context.Canceled)
	f.CloseEvidenceLatch()
	_, err = read(canceled)
	require.ErrorIs(t, err, sidecar.ErrLookupUnavailable)
}
