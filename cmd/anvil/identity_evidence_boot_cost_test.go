package main

import (
	"context"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/overlay/health"
	"github.com/BSVanon/Anvil/internal/overlay/lookups"
	"github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb"
)

func TestIdentityEvidenceBootCost(t *testing.T) {
	if testing.Short() {
		t.Skip("synthetic 10000-primary startup measurement")
	}
	dir := t.TempDir()
	seedIdentityBootCost(t, dir)
	first, before := measureIdentityBoot(t, dir, "first")
	second, after := measureIdentityBoot(t, dir, "second")
	require.Equal(t, 9300, first.Paired)
	require.Equal(t, 100, first.Repaired)
	require.EqualValues(t, 100, first.RIDMismatch)
	require.Zero(t, second.RIDMismatch)
	require.Equal(t, 9400, second.Paired)
	require.Zero(t, second.Repaired)
	for _, status := range []health.IdentityEvidenceStatus{first, second} {
		require.Equal(t, health.IdentityEvidenceComplete, status.State)
		require.True(t, status.CountsReadable)
		require.Equal(t, 500, status.Unresolved)
		require.Equal(t, 100, status.Refused)
		require.Zero(t, status.Pending)
	}
	require.Len(t, after, len(before))
	var increments int
	for key, value := range before {
		current, ok := after[key]
		require.True(t, ok, key)
		if value == current {
			continue
		}
		require.True(t, strings.HasPrefix(key, "lk_identity:v2:uv:"), key)
		require.JSONEq(t, `{"boots":1}`, value)
		require.JSONEq(t, `{"boots":2}`, current)
		increments++
	}
	require.Equal(t, 500, increments)
}

func seedIdentityBootCost(t *testing.T, dir string) {
	t.Helper()
	db := openIdentityEvidenceBootDB(t, dir)
	defer func() { require.NoError(t, db.Close()) }()
	f := newIdentityTFixture(t)
	valid := f.tx(t, 75, true)
	refused := f.tx(t, 76, true)
	refused.Outputs[0] = submitTOutput(1, 0x51)
	id := identityBootRevelationID(t, valid)
	for i := range 10000 {
		tx := valid
		if i < 100 {
			tx = refused
		}
		tx.LockTime = uint32(i)
		point := identityTPoint(tx, 0)
		suffix := point.Txid.String() + ":0"
		beef, err := transaction.NewBeefFromTransaction(tx)
		require.NoError(t, err)
		body, err := storage.StorableBEEFBytes(beef, &point.Txid)
		require.NoError(t, err)
		batch := new(leveldb.Batch)
		putLegacyOutput(t, batch, identityTTopic, point, submitT3103Score, len(body), false)
		if i >= 100 && i < 600 {
			body = []byte("unreadable")
		}
		batch.Put([]byte("beef3:"+point.Txid.String()), body)
		batch.Put([]byte("appl3:"+identityTTopic+":"+point.Txid.String()), nil)
		if i >= 600 {
			batch.Put([]byte("lk_identity:v2:rid:"+suffix), []byte(id))
			if i >= 700 {
				batch.Put([]byte("lk_identity:v2:rvo:"+id+":"+suffix), nil)
			}
		}
		require.NoError(t, db.Write(batch, nil))
	}
}

func measureIdentityBoot(t *testing.T, dir, label string) (health.IdentityEvidenceStatus, map[string]string) {
	t.Helper()
	rt := identityEvidenceRuntime(t, dir)
	defer rt.close()
	var mismatchBefore uint64
	rt.runIdentityEvidencePass = func(s *lookups.IdentityLookupService) error {
		mismatchBefore = s.IdentityEvidenceStatus().RIDMismatch
		return measureIdentityBootWork(t, label+" pass", func() error {
			return s.RunIdentityEvidencePass(context.Background())
		})
	}
	require.NoError(t, measureIdentityBootWork(t, label+" startup", func() error {
		rt.wireServices()
		return nil
	}))
	require.True(t, rt.identityLookup != nil && rt.identityLookup.IdentityEvidenceReady())
	status := rt.identityLookup.IdentityEvidenceStatus()
	status.RIDMismatch -= mismatchBefore
	rows := make(map[string]string)
	iter := rt.overlayDir.DB().NewIterator(nil, nil)
	defer iter.Release()
	for iter.Next() {
		rows[string(iter.Key())] = string(iter.Value())
	}
	require.NoError(t, iter.Error())
	return status, rows
}

func measureIdentityBootWork(t *testing.T, label string, run func() error) error {
	t.Helper()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	start := time.Now()
	err := run()
	elapsed := time.Since(start)
	runtime.ReadMemStats(&after)
	t.Logf("%s: wall=%s total_alloc_bytes=%d heap_start_bytes=%d heap_end_bytes=%d",
		label, elapsed, after.TotalAlloc-before.TotalAlloc, before.HeapAlloc, after.HeapAlloc)
	return err
}
