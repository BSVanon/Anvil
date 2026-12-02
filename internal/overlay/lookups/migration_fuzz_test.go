package lookups

import (
	"context"
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/overlay/declared/admission"
	"github.com/BSVanon/Anvil/internal/overlay/declared/differential"
	declaredlookup "github.com/BSVanon/Anvil/internal/overlay/declared/lookup"
	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

func FuzzMigrationQueryDifferential(f *testing.F) {
	files, err := differential.Load(differentialDir)
	if err != nil {
		f.Fatal(err)
	}
	names := []string{"offer", "listing", "vault"}
	for pairIndex, name := range names {
		for _, test := range files[name].Cases {
			if test.Kind == differential.KindQuery && test.Generate == nil && test.Query != nil && differential.Equal(test.Compiled, test.Declared) {
				f.Add(uint8(pairIndex), []byte(*test.Query))
			}
		}
	}
	f.Fuzz(func(t *testing.T, pairByte uint8, queryBytes []byte) {
		name := names[int(pairByte)%len(names)]
		file, pair := files[name], queryPairs()[name]
		metadata := recordMetadata(t, pair, file)
		compiledDB := newLookupDB(t)
		compiledService := pair.open(compiledDB)
		items := make([]declaredlookup.ReindexItem, 0, len(file.Records))
		for _, record := range file.Records {
			tx := transaction.NewTransaction()
			for _, output := range record.Outputs {
				locking := script.Script(output.Script)
				tx.AddOutput(&transaction.TransactionOutput{Satoshis: output.Satoshis, LockingScript: &locking})
			}
			var seconds *int64
			var stampText *string
			if record.AdmittedAt != "" {
				stamp, err := time.Parse(time.RFC3339, record.AdmittedAt)
				if err != nil {
					t.Fatal(err)
				}
				value := stamp.Unix()
				seconds, stampText = &value, &record.AdmittedAt
			}
			op := &transaction.Outpoint{Txid: *tx.TxID(), Index: record.Vout}
			legacy := metadata[record.ID]
			if pair.stamped {
				legacy = restamp(t, legacy, op.Txid.String()+"_"+migrationLiveUint(op.Index), stampText, 0)
			}
			if err := compiledService.BackfillFromLegacyMetadata(op, legacy); err != nil {
				t.Fatal(err)
			}
			items = append(items, declaredlookup.ReindexItem{Transaction: tx, Vout: record.Vout, AdmissionTime: seconds})
		}
		declaration := migrationLiveDeclaration(t, map[string]string{
			"offer": "tm_dex_swap.json", "listing": "tm_ordlock_listings.json", "vault": "tm_ordlock_buy_vaults.json",
		}[name])
		manager := admission.NewTopicManager(declaration)
		declaredService := newMigrationLiveDeclared(t, declaration, manager, newLookupDB(t))
		if err := declaredService.Reindex(context.Background(), &declaredlookup.SliceIterator{Items: items}); err != nil {
			t.Fatal(err)
		}
		question := &lookup.LookupQuestion{Service: pair.service, Query: json.RawMessage(queryBytes)}
		compiledAnswer, compiledErr := compiledService.Lookup(context.Background(), question)
		declaredAnswer, declaredErr := declaredService.Lookup(context.Background(), question)
		if (compiledErr == nil) != (declaredErr == nil) {
			t.Fatalf("pair=%s query=%q compiledErr=%v declaredErr=%v", name, queryBytes, compiledErr, declaredErr)
		}
		if compiledErr == nil && !slices.Equal(migrationLiveAnswer(compiledAnswer), migrationLiveAnswer(declaredAnswer)) {
			t.Fatalf("pair=%s query=%q compiled=%v declared=%v", name, queryBytes, migrationLiveAnswer(compiledAnswer), migrationLiveAnswer(declaredAnswer))
		}
	})
}
