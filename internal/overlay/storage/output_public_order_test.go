package storage

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/overlay/provenance"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/syndtr/goleveldb/leveldb/opt"
	"github.com/syndtr/goleveldb/leveldb/util"
)

// pausingRecordDB holds the first output-record read after it is armed until
// the test releases it, so a writer can be started inside that window.
type pausingRecordDB struct {
	database
	armed   atomic.Bool
	entered chan struct{}
	release chan struct{}
}

func (d *pausingRecordDB) Get(key []byte, ro *opt.ReadOptions) ([]byte, error) {
	value, err := d.database.Get(key, ro)
	// CompareAndSwap pauses exactly one read; later readers pass straight on.
	if strings.HasPrefix(string(key), prefixOutput) && d.armed.CompareAndSwap(true, false) {
		close(d.entered)
		<-d.release
	}
	return value, err
}

// TestPublicationIsOrderedWithSpendAndDelete starts a spend or delete while
// publication holds a record it read. The writer must wait for publication,
// so no public score key survives from the stale read. A later protected
// re-arrival of a deleted output must then stay off the public listing.
func TestPublicationIsOrderedWithSpendAndDelete(t *testing.T) {
	for _, tc := range []struct {
		name  string
		write func(*Storage, *transaction.Outpoint) error
	}{
		{"delete", func(s *Storage, op *transaction.Outpoint) error {
			return s.DeleteOutput(context.Background(), op, topicA)
		}},
		{"spend", func(s *Storage, op *transaction.Outpoint) error {
			return s.MarkUTXOsAsSpent(context.Background(), []*transaction.Outpoint{op}, topicA, makeHash(0xe2))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, db := newStore(t)
			pausing := &pausingRecordDB{database: db, entered: make(chan struct{}), release: make(chan struct{})}
			store := newStorage(pausing)
			if err := store.InitializeProvenance(context.Background(), true); err != nil {
				t.Fatal(err)
			}
			store.SetClock(func() time.Time { return time.Unix(10, 0) })
			txid := makeHash(0xd1)
			if err := store.InsertOutputs(ingress(provenance.IngressMember), topicA, txid, []uint32{0}, nil, nil, nil); err != nil {
				t.Fatal(err)
			}
			op := makeOutpoint(0xd1, 0)

			pausing.armed.Store(true)
			published := make(chan error, 1)
			go func() {
				published <- store.MakeOutputsPublic(context.Background(), topicA, []*transaction.Outpoint{op})
			}()
			<-pausing.entered
			written := make(chan error, 1)
			go func() { written <- tc.write(store, op) }()
			select {
			case err := <-written:
				t.Fatalf("%s finished while publication held a stale record read (err=%v)", tc.name, err)
			case <-time.After(100 * time.Millisecond):
			}
			close(pausing.release)
			if err := <-published; err != nil {
				t.Fatal(err)
			}
			if err := <-written; err != nil {
				t.Fatal(err)
			}
			if keys := publicScoreKeys(t, db); len(keys) != 0 {
				t.Fatalf("public score keys after %s: %q", tc.name, keys)
			}

			if tc.name != "delete" {
				return
			}
			store.SetClock(func() time.Time { return time.Unix(20, 0) })
			if err := store.InsertOutputs(ingress(provenance.IngressMember), topicA, txid, []uint32{0}, nil, nil, nil); err != nil {
				t.Fatal(err)
			}
			page, err := store.FindUTXOsForTopic(publicRequest(), topicA, 0, 0, false)
			if err != nil {
				t.Fatal(err)
			}
			if len(page) != 0 {
				t.Fatalf("protected re-arrival is publicly listed: %v", outpointStrings(page))
			}
		})
	}
}

func publicScoreKeys(t *testing.T, db database) []string {
	t.Helper()
	iter := db.NewIterator(util.BytesPrefix([]byte(prefixPublicScore)), nil)
	defer iter.Release()
	var keys []string
	for iter.Next() {
		keys = append(keys, string(iter.Key()))
	}
	if err := iter.Error(); err != nil {
		t.Fatal(err)
	}
	return keys
}
