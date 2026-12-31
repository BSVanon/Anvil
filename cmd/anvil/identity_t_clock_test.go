package main

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/lookups"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb/util"
)

func identityTConcurrentClock(t *testing.T, _ string) error {
	f := newIdentityTFixture(t)
	n := newFaultNode(t, t.TempDir(), nil, true)
	db := n.rt.overlayDir.DB()
	service, err := lookups.NewIdentityLookupService(n.rt.anvilStore, db)
	require.NoError(t, err)

	var now atomic.Int64
	now.Store(1000)
	service.SetAdmissionClockForTest(now.Load)
	const count = 5
	var txs [count]*transaction.Transaction
	for i := range txs {
		txs[i] = f.tx(t, byte(70+i), true)
	}

	var inserted [count]chan struct{}
	releaseFirst, releaseRest := make(chan struct{}), make(chan struct{})
	first := sync.OnceFunc(func() { close(releaseFirst) })
	rest := sync.OnceFunc(func() { close(releaseRest) })
	releases := make(map[chainhash.Hash]<-chan struct{}, count)
	arrivals := make(map[chainhash.Hash]chan struct{}, count)
	for i, tx := range txs {
		inserted[i] = make(chan struct{})
		arrivals[*tx.TxID()] = inserted[i]
		releases[*tx.TxID()] = releaseRest
	}
	releases[*txs[0].TxID()] = releaseFirst
	n.rt.v3Eng.Storage = identityTStorage{Storage: n.rt.anvilStore, afterInsert: func(ctx context.Context, id *chainhash.Hash) error {
		close(arrivals[*id])
		select {
		case <-releases[*id]:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}}
	var joined sync.WaitGroup
	defer func() { first(); rest(); joined.Wait() }()
	var done [count]chan error
	for i, tx := range txs {
		done[i] = make(chan error, 1)
		joined.Go(func() {
			steak, err := n.submit(t.Context(), tx, []string{identityTTopic}, engine.SubmitModeHistorical, false, nil)
			if err == nil && !faultAdmitted(steak, identityTTopic, 0) {
				err = fmt.Errorf("certificate %d was not admitted", i)
			}
			done[i] <- err
		})
	}
	for _, arrival := range inserted {
		require.NoError(t, faultAwait(t.Context(), arrival))
	}
	first()
	require.NoError(t, <-done[0])
	now.Store(100)
	rest()
	for _, result := range done[1:] {
		require.NoError(t, <-result)
	}

	const orderPrefix = "lk_identity:v2:ord:"
	iter := db.NewIterator(util.BytesPrefix([]byte(orderPrefix)), nil)
	defer iter.Release()
	var points []string
	var stamps []int64
	for iter.Next() {
		_, point, ok := strings.Cut(string(iter.Key()[len(orderPrefix):]), ":")
		require.True(t, ok)
		body, err := db.Get([]byte("lk_identity:item:"+point), nil)
		require.NoError(t, err)
		var item struct {
			AdmittedAt int64 `json:"admitted_at"`
		}
		require.NoError(t, json.Unmarshal(body, &item))
		points = append(points, strings.Replace(point, ":", ".", 1))
		stamps = append(stamps, item.AdmittedAt)
	}
	require.NoError(t, iter.Error())
	require.Len(t, points, count)
	times := []int64{1004, 1003, 1002, 1001, 1000}
	return faultKeepViolation(
		faultCheckRule("RR7", fmt.Sprintf("order rows must use distinct logical times across the backwards step, got %v", stamps),
			slices.Equal(stamps, times) && points[count-1] == identityTPoint(txs[0], 0).String()),
		identityTExpectLookup(t, n.view([]faultQuery{f.bySubject(t)}, nil), 1, "RR7", points...))
}
