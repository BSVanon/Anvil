package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	anviloverlay "github.com/BSVanon/Anvil/internal/overlay"
	"github.com/BSVanon/Anvil/internal/overlay/declared/admission"
	"github.com/BSVanon/Anvil/internal/overlay/declared/differential"
	declaredlookup "github.com/BSVanon/Anvil/internal/overlay/declared/lookup"
	migrationdata "github.com/BSVanon/Anvil/internal/overlay/declared/migration"
	"github.com/BSVanon/Anvil/internal/overlay/declared/migrationrun"
	anvilstorage "github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/BSVanon/Anvil/internal/overlay/v3engine"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	sdklookup "github.com/bsv-blockchain/go-sdk/overlay/lookup"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

func TestMigrationRouteFixturesMatchRecordedAnswers(t *testing.T) {
	dataDir := t.TempDir()
	fixtures := seedPreMigrationRouteFixtures(t, dataDir)
	directory, err := anviloverlay.NewDirectory(filepath.Join(dataDir, "overlay"))
	if err != nil {
		t.Fatal(err)
	}
	defer directory.Close()
	store := anvilstorage.New(directory.DB())
	if err := store.InitializeProvenance(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	if result, err := migrationrun.Seed(context.Background(), migrationrun.SeedOptions{
		DataDir: dataDir, OverlayExisted: true, Store: store, DB: directory.DB(), TopicMaxBytes: 256 << 20,
	}); err != nil || len(result.ReindexFailures) != 0 {
		t.Fatalf("seed result=%+v err=%v", result, err)
	}
	for pair, fixture := range fixtures {
		service := migratedFixtureService(t, directory, fixture)
		if fixture.offerOracle != nil {
			assertFixtureOfferAnswers(t, service, fixture)
		} else {
			for _, test := range fixture.cases {
				answer, err := service.Lookup(context.Background(), &sdklookup.LookupQuestion{Service: fixture.declaration.Service, Query: json.RawMessage(*test.Query)})
				if err != nil {
					t.Fatal(err)
				}
				got := fixtureFormulaIDs(t, answer, fixture)
				var want struct {
					Records []string `json:"records"`
				}
				if err := json.Unmarshal(test.Compiled, &want); err != nil || !slices.Equal(got, want.Records) {
					t.Fatalf("%s %s records=%v compiled=%v err=%v", pair, test.ID, got, want.Records, err)
				}
			}
		}
		for id, want := range fixture.compatibility {
			outpoint := fixtureOutpoint(t, fixture, id)
			got, present, err := service.CompatibilityMetadata(outpoint)
			if err != nil || !present || !differential.Equal(got, want) {
				t.Fatalf("%s compatibility present=%v err=%v\ngot=%s\ncompiled=%s", id, present, err, got, want)
			}
		}
	}
}

func migratedFixtureService(t testing.TB, directory *anviloverlay.Directory, fixture *migrationRouteFixture) *declaredlookup.LookupService {
	t.Helper()
	data, err := migrationdata.FS.ReadFile(fixture.declaration.Manager + ".json")
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(data)
	service, err := declaredlookup.New(fixture.declaration, directory.DB(), admission.NewTopicManager(fixture.declaration), declaredlookup.Options{
		Namespace: v3engine.DeclaredNamespace(fixture.declaration.Manager, hex.EncodeToString(digest[:])),
	})
	if err != nil {
		t.Fatal(err)
	}
	return service
}

func assertFixtureOfferAnswers(t testing.TB, service *declaredlookup.LookupService, fixture *migrationRouteFixture) {
	t.Helper()
	queries := []json.RawMessage{json.RawMessage(`{"list":"all"}`)}
	filtered, _ := json.Marshal(map[string]string{"maker": fixture.offerOracle.maker})
	queries = append(queries, filtered)
	for _, query := range queries {
		answer, err := service.Lookup(context.Background(), &sdklookup.LookupQuestion{Service: fixture.declaration.Service, Query: query})
		if err != nil {
			t.Fatal(err)
		}
		outpoints := make([]string, len(answer.Formulas))
		for i, formula := range answer.Formulas {
			outpoints[i] = migrationOutpointText(formula.Outpoint.Txid.String(), formula.Outpoint.Index)
		}
		encoded, _ := json.Marshal(outpoints)
		digest := sha256.Sum256(encoded)
		if len(outpoints) != fixture.offerOracle.count || hex.EncodeToString(digest[:]) != fixture.offerOracle.digest {
			t.Fatalf("offer count/hash=%d/%x compiled=%d/%s", len(outpoints), digest, fixture.offerOracle.count, fixture.offerOracle.digest)
		}
	}
}

func fixtureFormulaIDs(t testing.TB, answer *sdklookup.LookupAnswer, fixture *migrationRouteFixture) []string {
	t.Helper()
	ids := make([]string, len(answer.Formulas))
	for i, formula := range answer.Formulas {
		key := migrationOutpointText(formula.Outpoint.Txid.String(), formula.Outpoint.Index)
		id, ok := fixture.recordIDs[key]
		if !ok {
			t.Fatalf("unknown formula outpoint %s", key)
		}
		ids[i] = id
	}
	return ids
}

func fixtureOutpoint(t testing.TB, fixture *migrationRouteFixture, id string) *transaction.Outpoint {
	t.Helper()
	for text, recordID := range fixture.recordIDs {
		if recordID != id {
			continue
		}
		parts := strings.Split(text, ":")
		txid, err := chainhash.NewHashFromHex(parts[0])
		if err != nil {
			t.Fatal(err)
		}
		vout, err := strconv.ParseUint(parts[1], 10, 32)
		if err != nil {
			t.Fatal(err)
		}
		return &transaction.Outpoint{Txid: *txid, Index: uint32(vout)}
	}
	t.Fatalf("outpoint for %s is absent", id)
	return nil
}
