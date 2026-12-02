package storage

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

func TestMigrateClassifiesRecordsCreatedAfterActivation(t *testing.T) {
	for _, test := range []struct {
		name   string
		closed bool
	}{
		{name: "open", closed: false},
		{name: "closed", closed: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			db := newMigrationDB(t)
			store := New(db)
			if err := store.InitializeProvenance(context.Background(), true); err != nil {
				t.Fatal(err)
			}
			seedLegacyOutput(t, db, topicA, 0x91, 0, false)
			if _, err := Migrate(context.Background(), db, MigrateOptions{
				Closed: test.closed,
				Clock:  func() time.Time { return time.Unix(1234, 0) },
			}); err != nil {
				t.Fatal(err)
			}

			op := &transaction.Outpoint{Txid: *makeHash(0x91), Index: 0}
			marked, err := db.Has(protectedKey(topicA, op), nil)
			if err != nil {
				t.Fatal(err)
			}
			if marked != test.closed {
				t.Fatalf("protected marker = %v, want %v", marked, test.closed)
			}
			page, err := store.FindUTXOsForTopic(publicRequest(), topicA, 0, 0, false)
			if test.closed {
				if err != nil || len(page) != 0 {
					t.Fatalf("closed public page = %+v, %v", page, err)
				}
				if _, err := store.FindOutput(publicRequest(), op, &[]string{topicA}[0], nil, false); !errors.Is(err, engine.ErrNotFound) {
					t.Fatalf("closed public node read = %v", err)
				}
				return
			}
			if err != nil || len(page) != 1 || page[0].Outpoint != *op {
				t.Fatalf("open public page = %+v, %v", page, err)
			}
		})
	}
}
