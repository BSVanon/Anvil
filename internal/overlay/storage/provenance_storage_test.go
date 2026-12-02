package storage

import (
	"context"
	"errors"
	"math/rand"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/overlay/provenance"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

func publicRequest() context.Context {
	return provenance.WithRequester(context.Background(), provenance.RequesterPublic)
}

func ingress(kind provenance.Ingress) context.Context {
	return provenance.WithIngress(context.Background(), kind)
}

func TestProvenanceFirstSeenWinsAndPublicReadFloor(t *testing.T) {
	store, db := newStore(t)
	txid := makeHash(0x61)
	store.SetClock(func() time.Time { return time.Unix(10, 0) })
	if err := store.InsertOutputs(ingress(provenance.IngressMember), topicA, txid, []uint32{0}, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	store.SetClock(func() time.Time { return time.Unix(20, 0) })
	if err := store.InsertOutputs(ingress(provenance.IngressPublic), topicA, txid, []uint32{0, 1}, nil, nil, nil); err != nil {
		t.Fatal(err)
	}

	protected := &transaction.Outpoint{Txid: *txid, Index: 0}
	public := &transaction.Outpoint{Txid: *txid, Index: 1}
	if exists, _ := db.Has(protectedKey(topicA, protected), nil); !exists {
		t.Fatal("member marker was not stored")
	}
	if exists, _ := db.Has(protectedKey(topicA, public), nil); exists {
		t.Fatal("public output acquired a protected marker")
	}
	internal, err := store.FindOutput(context.Background(), protected, &[]string{topicA}[0], nil, false)
	if err != nil || internal.Score != 10 {
		t.Fatalf("first-seen record = %+v, %v", internal, err)
	}
	internalBatch, err := store.FindOutputs(context.Background(), []*transaction.Outpoint{protected, public}, topicA, nil, false)
	if err != nil || internalBatch[0] == nil || internalBatch[1] == nil {
		t.Fatalf("unmarked batch changed by provenance = %+v, %v", internalBatch, err)
	}
	internalByTx, err := store.FindOutputsForTransaction(context.Background(), txid, false)
	if err != nil || len(internalByTx) != 2 {
		t.Fatalf("unmarked transaction read changed by provenance = %+v, %v", internalByTx, err)
	}
	internalPage, err := store.FindUTXOsForTopic(context.Background(), topicA, 0, 0, false)
	if err != nil || len(internalPage) != 2 {
		t.Fatalf("unmarked topic read changed by provenance = %+v, %v", internalPage, err)
	}
	if _, err := store.FindOutput(publicRequest(), protected, &[]string{topicA}[0], nil, false); !errors.Is(err, engine.ErrNotFound) {
		t.Fatalf("public protected lookup = %v", err)
	}
	batch, err := store.FindOutputs(publicRequest(), []*transaction.Outpoint{protected, public}, topicA, nil, false)
	if err != nil || batch[0] != nil || batch[1] == nil {
		t.Fatalf("public batch = %+v, %v", batch, err)
	}
	byTx, err := store.FindOutputsForTransaction(publicRequest(), txid, false)
	if err != nil || len(byTx) != 1 || byTx[0].Outpoint.Index != 1 {
		t.Fatalf("public transaction outputs = %+v, %v", byTx, err)
	}
	if err := store.LoadAncillaryBeef(publicRequest(), internal); !errors.Is(err, engine.ErrNotFound) {
		t.Fatalf("public ancillary protected output = %v", err)
	}
	page, err := store.FindUTXOsForTopic(publicRequest(), topicA, 0, 0, false)
	if err != nil || len(page) != 1 || page[0].Outpoint.Index != 1 {
		t.Fatalf("public UTXOs = %+v, %v", page, err)
	}

	publicFirstTx := makeHash(0x60)
	if err := store.InsertOutputs(ingress(provenance.IngressPublic), topicA, publicFirstTx, []uint32{0}, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := store.InsertOutputs(ingress(provenance.IngressMember), topicA, publicFirstTx, []uint32{0}, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	publicFirst := &transaction.Outpoint{Txid: *publicFirstTx, Index: 0}
	if exists, _ := db.Has(protectedKey(topicA, publicFirst), nil); exists {
		t.Fatal("member re-arrival changed a first-seen public output")
	}
}

func TestProvenanceIndexesFollowSpendAndDelete(t *testing.T) {
	store, db := newStore(t)
	if err := store.InitializeProvenance(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	publicTx, protectedTx := makeHash(0x62), makeHash(0x63)
	if err := store.InsertOutputs(ingress(provenance.IngressPublic), topicA, publicTx, []uint32{0}, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := store.InsertOutputs(ingress(provenance.IngressMember), topicA, protectedTx, []uint32{0}, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	publicOp := &transaction.Outpoint{Txid: *publicTx, Index: 0}
	protectedOp := &transaction.Outpoint{Txid: *protectedTx, Index: 0}
	if exists, _ := db.Has(publicScoreKey(topicA, 1700000000, publicOp), nil); !exists {
		t.Fatal("active public output missing score entry")
	}
	if err := store.MarkUTXOsAsSpent(context.Background(), []*transaction.Outpoint{publicOp, protectedOp}, topicA, makeHash(0x64)); err != nil {
		t.Fatal(err)
	}
	if exists, _ := db.Has(publicScoreKey(topicA, 1700000000, publicOp), nil); exists {
		t.Fatal("spent public score entry remains")
	}
	if exists, _ := db.Has(protectedKey(topicA, protectedOp), nil); !exists {
		t.Fatal("spend removed protected marker")
	}
	if err := store.DeleteOutput(context.Background(), protectedOp, topicA); err != nil {
		t.Fatal(err)
	}
	if exists, _ := db.Has(protectedKey(topicA, protectedOp), nil); exists {
		t.Fatal("delete left protected marker")
	}
}

func TestPublicPagingPropertyActiveAndInactiveWithMarkers(t *testing.T) {
	for _, mode := range []struct {
		name   string
		active bool
	}{{"active", true}, {"inactive_markers", false}} {
		t.Run(mode.name, func(t *testing.T) {
			store, _ := newStore(t)
			if mode.active {
				if err := store.InitializeProvenance(context.Background(), true); err != nil {
					t.Fatal(err)
				}
			}
			populateRandomProvenance(t, store, 3901)
			checkRandomPublicPages(t, store, 3901)
		})
	}
}

func populateRandomProvenance(t *testing.T, store *Storage, seed int64) {
	t.Helper()
	rng := rand.New(rand.NewSource(seed))
	topics := []string{topicA, topicB, "tm_gamma"}
	seedByte := byte(1)
	for _, topic := range topics {
		for i := 0; i < 40; i++ {
			score := int64(1000 + i/3)
			store.SetClock(func() time.Time { return time.Unix(score, 0) })
			kind := provenance.IngressPublic
			if i >= 9 && rng.Intn(3) == 0 {
				kind = provenance.IngressMember
			}
			if err := store.InsertOutputs(ingress(kind), topic, makeHash(seedByte), []uint32{uint32(i)}, nil, nil, nil); err != nil {
				t.Fatal(err)
			}
			seedByte++
		}
	}
}

func checkRandomPublicPages(t *testing.T, store *Storage, seed int64) {
	t.Helper()
	rng := rand.New(rand.NewSource(seed + 1))
	for _, topic := range []string{topicA, topicB, "tm_gamma"} {
		all, err := store.FindUTXOsForTopic(context.Background(), topic, 0, 0, false)
		if err != nil {
			t.Fatal(err)
		}
		expected := visibleOutputs(t, store, all)
		for trial := 0; trial < 40; trial++ {
			since := float64(950 + rng.Intn(180))
			limit := uint32(1 + rng.Intn(9))
			want := selectPage(expected, since, limit)
			got, err := store.FindUTXOsForTopic(publicRequest(), topic, since, limit, false)
			if err != nil || !reflect.DeepEqual(outpointStrings(got), outpointStrings(want)) {
				t.Fatalf("since=%v limit=%d got=%v want=%v err=%v", since, limit, outpointStrings(got), outpointStrings(want), err)
			}
		}
		var concatenated []*engine.Output
		seen := make(map[string]struct{})
		since := float64(0)
		crossedEqualScore := false
		for {
			page, err := store.FindUTXOsForTopic(publicRequest(), topic, since, 7, false)
			if err != nil {
				t.Fatal(err)
			}
			if len(page) == 0 {
				break
			}
			maxScore := page[len(page)-1].Score
			pageAtMax, allAtMax := 0, 0
			newOnPage := 0
			for _, item := range page {
				if item.Score == maxScore {
					pageAtMax++
				}
				key := item.Outpoint.String()
				if _, ok := seen[key]; !ok {
					seen[key] = struct{}{}
					concatenated = append(concatenated, item)
					newOnPage++
				}
			}
			for _, item := range expected {
				if item.Score == maxScore {
					allAtMax++
				}
			}
			if pageAtMax < allAtMax {
				crossedEqualScore = true
			}
			if newOnPage == 0 {
				break
			}
			since = maxScore
		}
		if !crossedEqualScore {
			t.Fatal("test data did not carry an equal-score group across a page boundary")
		}
		if !reflect.DeepEqual(outpointStrings(concatenated), outpointStrings(expected)) {
			t.Fatalf("concatenated=%v want=%v", outpointStrings(concatenated), outpointStrings(expected))
		}
	}
}

func visibleOutputs(t *testing.T, store *Storage, all []*engine.Output) []*engine.Output {
	t.Helper()
	out := make([]*engine.Output, 0, len(all))
	for _, item := range all {
		visible, err := store.FindOutput(publicRequest(), &item.Outpoint, &item.Topic, nil, false)
		if errors.Is(err, engine.ErrNotFound) {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, visible)
	}
	return out
}

func selectPage(all []*engine.Output, since float64, limit uint32) []*engine.Output {
	out := make([]*engine.Output, 0, limit)
	for _, item := range all {
		if item.Score < since {
			continue
		}
		out = append(out, item)
		if uint32(len(out)) == limit {
			break
		}
	}
	return out
}

func outpointStrings(outputs []*engine.Output) []string {
	out := make([]string, len(outputs))
	for i, item := range outputs {
		out[i] = item.Outpoint.String()
	}
	return out
}

func TestStorageKeyPrefixesArePairwiseDisjoint(t *testing.T) {
	prefixes := KeyPrefixes()
	for i, left := range prefixes {
		if !strings.HasSuffix(left, ":") {
			t.Fatalf("prefix %q is not terminated", left)
		}
		for _, right := range prefixes[i+1:] {
			if strings.HasPrefix(left, right) || strings.HasPrefix(right, left) {
				t.Fatalf("storage prefixes overlap: %q and %q", left, right)
			}
		}
	}
}
