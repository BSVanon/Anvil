package gossip

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"math/rand"
	"path/filepath"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/BSVanon/Anvil/internal/overlay/provenance"
	anvilstorage "github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/syndtr/goleveldb/leveldb"
)

const invariantCasesPerSeed = 12

var invariantSeeds = []int64{0x3900_00a1, 0x3900_00b2}

type generatedInvariantCase struct {
	closed             bool
	allowed            bool
	unlisted           bool
	sourceClass        bool
	sourcePrivate      bool
	destinationClass   bool
	destinationPrivate bool
	policyAllows       bool
}

type invariantFieldCoverage map[string]int

func (c invariantFieldCoverage) read(name string, value bool) bool {
	c[name]++
	return value
}

func (c invariantFieldCoverage) requireAll(t *testing.T) {
	t.Helper()
	for _, name := range []string{
		"closed", "allowed", "unlisted", "source_class", "source_exposure",
		"destination_class", "destination_exposure", "send_policy",
	} {
		if c[name] == 0 {
			t.Fatalf("generated field %q was never read", name)
		}
	}
}

// gaspRequesterPropertySeam is intentionally a table: MD2 can append its
// authenticated-member requester case without adding a skipped test.
var gaspRequesterPropertySeam = []struct {
	name              string
	ctx               func() context.Context
	seesProtectedData bool
}{
	{name: "canonical_public", ctx: func() context.Context {
		return provenance.WithRequester(context.Background(), provenance.RequesterPublic)
	}},
	{name: "member", ctx: func() context.Context {
		return provenance.WithRequester(context.Background(), provenance.RequesterMember)
	}, seesProtectedData: true},
}

func TestPrivacyBoundaryInvariantSuite(t *testing.T) {
	started := time.Now()
	t.Run("seeded_cross_family_topologies", runSeededInvariantProperties)
	t.Run("mb_legacy_migration_and_restart", runEnvelopeLegacyMigrationInvariant)
	t.Run("md1_legacy_migration_and_restart", runGASPLegacyMigrationInvariant)
	t.Logf("privacy invariant suite runtime: %s", time.Since(started))
}

func runSeededInvariantProperties(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "overlay")
	db, err := leveldb.OpenFile(dbPath, nil)
	if err != nil {
		t.Fatal(err)
	}
	store := anvilstorage.New(db)
	if err := store.InitializeProvenance(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	coverage := make(invariantFieldCoverage)
	caseNumber := 0
	for _, seed := range invariantSeeds {
		rng := rand.New(rand.NewSource(seed)) // #nosec G404 -- deterministic property generator
		for i := 0; i < invariantCasesPerSeed; i++ {
			generated := generateInvariantCase(rng, i)
			topology := readGeneratedTopology(coverage, generated)
			origin := runGeneratedGossipFamilies(t, seed, i, topology)

			hash := generatedHash(seed, i)
			ingress := provenance.IngressPublic
			if origin.Floor == envelope.EgressMembersOnly {
				ingress = provenance.IngressMember
			}
			if err := store.InsertOutputs(provenance.WithIngress(context.Background(), ingress), "tm_property", &hash, []uint32{0}, nil, nil, nil); err != nil {
				t.Fatalf("seed=%#x case=%d GASP insert: %v", seed, i, err)
			}
			op := &transaction.Outpoint{Txid: hash, Index: 0}
			for _, requester := range gaspRequesterPropertySeam {
				_, findErr := store.FindOutput(requester.ctx(), op, &[]string{"tm_property"}[0], nil, false)
				visible := !topology.protected || requester.seesProtectedData
				if !visible && !errors.Is(findErr, engine.ErrNotFound) {
					t.Fatalf("seed=%#x case=%d family=gasp_%s leaked protected output: %v", seed, i, requester.name, findErr)
				}
				if visible && findErr != nil {
					t.Fatalf("seed=%#x case=%d family=gasp_%s hid visible output: %v", seed, i, requester.name, findErr)
				}
			}

			caseNumber++
			if caseNumber == len(invariantSeeds)*invariantCasesPerSeed/2 {
				if err := db.Close(); err != nil {
					t.Fatal(err)
				}
				db, err = leveldb.OpenFile(dbPath, nil)
				if err != nil {
					t.Fatal(err)
				}
				store = anvilstorage.New(db)
				if err := store.InitializeProvenance(context.Background(), false); err != nil {
					t.Fatalf("mid-run restart: %v", err)
				}
			}
		}
	}
	coverage.requireAll(t)
}

func generateInvariantCase(rng *rand.Rand, index int) generatedInvariantCase {
	if index == 0 {
		return generatedInvariantCase{closed: true, allowed: true, destinationClass: true, policyAllows: true}
	}
	if index == 1 {
		return generatedInvariantCase{sourceClass: true, sourcePrivate: true, policyAllows: true}
	}
	if index == 2 {
		return generatedInvariantCase{destinationClass: true, policyAllows: false}
	}
	if index == 3 {
		return generatedInvariantCase{unlisted: true, policyAllows: true}
	}
	generated := generatedInvariantCase{
		closed: rng.Intn(2) == 0, unlisted: rng.Intn(2) == 0,
		sourceClass: rng.Intn(2) == 0, sourcePrivate: rng.Intn(2) == 0,
		destinationClass: rng.Intn(2) == 0, destinationPrivate: rng.Intn(2) == 0,
		policyAllows: rng.Intn(2) == 0,
	}
	generated.allowed = generated.closed || rng.Intn(2) == 0
	return generated
}

func generatedHash(seed int64, index int) chainhash.Hash {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%d:%d", seed, index)))
	return chainhash.Hash(sum)
}

func runEnvelopeLegacyMigrationInvariant(t *testing.T) {
	path := t.TempDir()
	db, err := leveldb.OpenFile(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	key, _ := ec.NewPrivateKey()
	env := &envelope.Envelope{Type: "data", Topic: "legacy:protected", Payload: "old", Durable: true, Timestamp: 1}
	env.Sign(key)
	raw, _ := env.Marshal()
	if err := db.Put([]byte("d:"+env.Topic+":"+env.Key()), raw, nil); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	var migrations []string
	store, err := envelope.NewStore(path, 3600, 65536, func(name string) error {
		migrations = append(migrations, name)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if store.OriginFor(env).Floor != envelope.EgressMembersOnly {
		t.Fatal("pre-v3.9 envelope did not migrate fail-closed")
	}
	if page, err := store.QueryGossipTopicPrefix("legacy", 10, envelope.PageCursor{}, false, true); err != nil || len(page) != 0 {
		t.Fatalf("migrated envelope public page = %d, %v", len(page), err)
	}
	if len(migrations) != 2 {
		t.Fatalf("MB migrations = %v, want index and origin", migrations)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = envelope.NewStore(path, 3600, 65536, func(name string) error { return fmt.Errorf("migration repeated: %s", name) })
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
}

func runGASPLegacyMigrationInvariant(t *testing.T) {
	path := filepath.Join(t.TempDir(), "overlay")
	db, err := leveldb.OpenFile(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	store := anvilstorage.New(db)
	hash := generatedHash(0x380, 1)
	if err := store.InsertOutputs(context.Background(), "tm_legacy", &hash, []uint32{0}, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	db, err = leveldb.OpenFile(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	store = anvilstorage.New(db)
	if err := store.InitializeProvenance(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	op := &transaction.Outpoint{Txid: hash, Index: 0}
	topic := "tm_legacy"
	if _, err := store.FindOutput(provenance.WithRequester(context.Background(), provenance.RequesterPublic), op, &topic, nil, false); !errors.Is(err, engine.ErrNotFound) {
		t.Fatalf("pre-v3.9 GASP output leaked after migration: %v", err)
	}
}
