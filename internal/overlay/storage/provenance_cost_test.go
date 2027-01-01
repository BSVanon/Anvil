package storage

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/overlay/provenance"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/iterator"
	"github.com/syndtr/goleveldb/leveldb/opt"
	"github.com/syndtr/goleveldb/leveldb/util"
)

type countingDatabase struct {
	database
	gets      []string
	has       []string
	iterators []string
	writes    []int
	puts      []string
	deletes   []string
}

func (d *countingDatabase) Get(key []byte, ro *opt.ReadOptions) ([]byte, error) {
	d.gets = append(d.gets, string(key))
	return d.database.Get(key, ro)
}

func (d *countingDatabase) Has(key []byte, ro *opt.ReadOptions) (bool, error) {
	d.has = append(d.has, string(key))
	return d.database.Has(key, ro)
}

func (d *countingDatabase) Put(key, value []byte, wo *opt.WriteOptions) error {
	d.puts = append(d.puts, string(key))
	return d.database.Put(key, value, wo)
}

func (d *countingDatabase) Delete(key []byte, wo *opt.WriteOptions) error {
	d.deletes = append(d.deletes, string(key))
	return d.database.Delete(key, wo)
}

func (d *countingDatabase) Write(batch *leveldb.Batch, wo *opt.WriteOptions) error {
	d.writes = append(d.writes, batch.Len())
	return d.database.Write(batch, wo)
}

func (d *countingDatabase) NewIterator(slice *util.Range, ro *opt.ReadOptions) iterator.Iterator {
	start := ""
	if slice != nil {
		start = string(slice.Start)
	}
	d.iterators = append(d.iterators, start)
	return d.database.NewIterator(slice, ro)
}

func (d *countingDatabase) reset() {
	d.gets, d.has, d.iterators = nil, nil, nil
	d.writes, d.puts, d.deletes = nil, nil, nil
}

func (d *countingDatabase) provenanceDataReads() int {
	count := 0
	for _, keys := range [][]string{d.gets, d.has, d.iterators} {
		for _, key := range keys {
			if strings.HasPrefix(key, prefixProtected) || strings.HasPrefix(key, prefixPublicScore) {
				count++
			}
		}
	}
	return count
}

func TestInactiveNodeDayToDayCost(t *testing.T) {
	_, db := newStore(t)
	initial := New(db)
	if err := initial.InitializeProvenance(context.Background(), false); err != nil {
		t.Fatal(err)
	}

	counter := &countingDatabase{database: db}
	store := newStorage(counter)
	txid := makeHash(0x81)
	if err := store.InsertOutputs(ingress(provenance.IngressPublic), topicA, txid, []uint32{0}, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	// Four output keys, the applied fence, the owed record, and two sequences.
	if len(counter.writes) != 1 || counter.writes[0] != 8 {
		t.Fatalf("inactive public insert batch sizes=%v want [8]", counter.writes)
	}
	if reads := counter.provenanceDataReads(); reads != 0 {
		t.Fatalf("inactive public insert touched provenance data prefixes %d times", reads)
	}

	counter.reset()
	page, err := store.FindUTXOsForTopic(publicRequest(), topicA, 0, 1, false)
	if err != nil || len(page) != 1 {
		t.Fatalf("public page len=%d, %v", len(page), err)
	}
	if reads := counter.provenanceDataReads(); reads != 0 {
		t.Fatalf("inactive public page touched provenance data prefixes %d times", reads)
	}

	counter.reset()
	op := &transaction.Outpoint{Txid: *txid, Index: 0}
	if _, err := store.FindOutput(publicRequest(), op, &[]string{topicA}[0], nil, false); err != nil {
		t.Fatal(err)
	}
	if reads := counter.provenanceDataReads(); reads != 0 {
		t.Fatalf("inactive public node read touched provenance data prefixes %d times", reads)
	}

	counter.reset()
	restarted := newStorage(counter)
	if err := restarted.InitializeProvenance(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	if len(counter.writes) != 0 || len(counter.puts) != 0 || len(counter.deletes) != 0 {
		t.Fatalf("second boot wrote state: batch=%v puts=%v deletes=%v", counter.writes, counter.puts, counter.deletes)
	}
	if reads := counter.provenanceDataReads(); reads != 1 {
		t.Fatalf("second boot provenance data reads=%d want one bounded protected seek", reads)
	}
}

func TestPublicListingLoadsOnlyThePublicRecordAtTenThousandProtected(t *testing.T) {
	_, db := newStore(t)
	counter := &countingDatabase{database: db}
	store := newStorage(counter)
	if err := store.InitializeProvenance(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	store.SetClock(func() time.Time { return time.Unix(1, 0) })
	outputs := make([]uint32, 10_000)
	for i := range outputs {
		outputs[i] = uint32(i)
	}
	if err := store.InsertOutputs(ingress(provenance.IngressMember), topicA, makeHash(0x82), outputs, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	store.SetClock(func() time.Time { return time.Unix(2, 0) })
	publicTx := makeHash(0x83)
	if err := store.InsertOutputs(ingress(provenance.IngressPublic), topicA, publicTx, []uint32{0}, nil, nil, nil); err != nil {
		t.Fatal(err)
	}

	counter.reset()
	page, err := store.FindUTXOsForTopic(publicRequest(), topicA, 0, 1, false)
	if err != nil || len(page) != 1 || page[0].Outpoint.Txid != *publicTx {
		t.Fatalf("public page=%v err=%v", outpointStrings(page), err)
	}
	outputLoads := 0
	for _, key := range counter.gets {
		if strings.HasPrefix(key, prefixOutput) {
			outputLoads++
		}
	}
	protectedChecks := 0
	for _, key := range counter.has {
		if strings.HasPrefix(key, prefixProtected) {
			protectedChecks++
		}
	}
	if outputLoads != 1 || protectedChecks != 0 {
		t.Fatalf("public limit=1 loaded %d output records and made %d protected-key checks; want 1 and 0", outputLoads, protectedChecks)
	}
}
