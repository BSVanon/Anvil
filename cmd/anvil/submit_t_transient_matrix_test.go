package main

import (
	"bytes"
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/headers"
	"github.com/BSVanon/Anvil/internal/overlay/declared"
	declaredlookup "github.com/BSVanon/Anvil/internal/overlay/declared/lookup"
	"github.com/BSVanon/Anvil/internal/overlay/lookupguard"
	"github.com/BSVanon/Anvil/internal/overlay/lookups"
	"github.com/BSVanon/Anvil/internal/overlay/overlayctx"
	"github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/BSVanon/Anvil/internal/overlay/topics"
	"github.com/BSVanon/Anvil/internal/overlay/v3engine"
	"github.com/bsv-blockchain/go-overlay-discovery-services/pkg/ship"
	"github.com/bsv-blockchain/go-overlay-discovery-services/pkg/slap"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/iterator"
	"github.com/syndtr/goleveldb/leveldb/opt"
	"github.com/syndtr/goleveldb/leveldb/util"
)

type transientReadDB struct {
	*leveldb.DB
	key        []byte
	left, hits int
}

func (db *transientReadDB) fails(key []byte) bool {
	if db.left == 0 || !bytes.Equal(key, db.key) {
		return false
	}
	db.hits++
	if db.left > 0 {
		db.left--
	}
	return true
}

func (db *transientReadDB) Get(key []byte, opts *opt.ReadOptions) ([]byte, error) {
	if db.fails(key) {
		return nil, leveldb.ErrClosed
	}
	return db.DB.Get(key, opts)
}

func (db *transientReadDB) Has(key []byte, opts *opt.ReadOptions) (bool, error) {
	if db.fails(key) {
		return false, leveldb.ErrClosed
	}
	return db.DB.Has(key, opts)
}

func (db *transientReadDB) NewIterator(r *util.Range, opts *opt.ReadOptions) iterator.Iterator {
	if r != nil && db.fails(r.Start) {
		return iterator.NewEmptyIterator(leveldb.ErrClosed)
	}
	return db.DB.NewIterator(r, opts)
}

type transientIdentityAdmission struct {
	engine.LookupService
	hits *int
}

func (s transientIdentityAdmission) OutputAdmittedByTopic(context.Context, *engine.OutputAdmittedByTopic) error {
	(*s.hits)++
	return storage.WrapReadError(leveldb.ErrClosed)
}

func TestSubmitTTransientBoundaryMatrix(t *testing.T) {
	const (
		construction = "declared-construction-loses-pending-admission"
		namespace    = "declared-namespace-scan"
		owedScan     = "engine-owed-scan"
	)
	for _, cell := range []struct {
		name, service, engineKey string
		sweep, doctorFirst       bool
	}{
		{"messagebox-lookup-read-retires-healthy-work", topics.MessageBoxLookupServiceName, "", false, false},
		{"messagebox-lookup-read-doctor", topics.MessageBoxLookupServiceName, "", false, true},
		{"uhrp-boot-probe", topics.UHRPLookupServiceName, "", true, false},
		{"uhrp-primary", topics.UHRPLookupServiceName, "", false, false},
		{"identity-primary", identityTService, "", false, false},
		{"kvstore-primary", topics.KVStoreLookupServiceName, "", false, false},
		{"ump-primary", topics.UMPLookupServiceName, "", false, false},
		{"ship-adapter", ship.Service, "", false, false},
		{"slap-adapter", slap.Service, "", false, false},
		{"declared-primary", submitTService, "", false, false},
		{"declared-boot-probe", submitTService, "", true, false},
		{construction, submitTService, "owe:%[1]s:%[2]s", false, false},
		{namespace, submitTService, "", false, false},
		{owedScan, topics.UHRPLookupServiceName, "owe:", false, false},
		{"engine-owed", topics.UHRPLookupServiceName, "owe:%[1]s:%[2]s", false, false},
		{"engine-output", submitTService, "ovl3:%[1]s:%[2]s:0", false, false},
		{"engine-admission-beef", submitTService, "beef3:%[2]s", false, false},
		{"engine-applied-fence", submitTService, "appl3:%[1]s:%[2]s", false, false},
		{"engine-tx-index", submitTService, "txi3:%[2]s:%[1]s:0", false, false},
	} {
		t.Run(cell.name, func(t *testing.T) {
			input := submitTCallbackInput(t, cell.service)
			dir := t.TempDir()
			lookupPath := filepath.Join(dir, "lookup")
			open := func(path string) *leveldb.DB {
				t.Helper()
				db, err := leveldb.OpenFile(path, nil)
				require.NoError(t, err)
				t.Cleanup(func() { _ = db.Close() })
				return db
			}
			db := open(filepath.Join(dir, "overlay"))
			lookupDB := db
			builtins := []string{topics.UHRPTopicName, topics.UMPTopicName, topics.KVStoreTopicName, topics.MessageBoxTopicName}
			if cell.service == identityTService {
				builtins = []string{topics.IdentityTopicName}
			} else {
				lookupDB = open(lookupPath)
			}
			head, err := headers.NewTestStore(filepath.Join(dir, "headers"))
			require.NoError(t, err)
			t.Cleanup(func() { _ = head.Close() })
			cfg := &v3engine.Config{Storage: storage.New(db), LookupDB: lookupDB, HeadersStore: head, HostingURL: "https://node.invalid", BuiltinTopics: builtins}
			if cell.service == submitTService {
				cfg.DeclaredDir = filepath.Join(dir, "topics")
				submitTDeclaration(t, dir, false)
			}
			var declaredService *declaredlookup.LookupService
			cfg.OnDeclaredLoad = func(_ []declared.Loaded, _ []declared.Refused, services map[string]*declaredlookup.LookupService, _ map[string]bool) {
				declaredService = services[submitTService]
			}
			_, err = v3engine.New(cfg)
			require.NoError(t, err)
			pair := storage.OwedPair{Topic: input.topic, Txid: *input.tx.TxID()}
			ctx := t.Context()
			seedService := declaredService
			if declaredService != nil && !cell.sweep {
				current, err := declaredService.IsComplete()
				require.NoError(t, err)
				require.True(t, current)
				token := overlayctx.IntentToken{1}
				require.NoError(t, declaredService.PrepareTransitions(&pair.Txid, token, []uint32{0}, nil))
				ctx = overlayctx.WithIntentToken(ctx, token)
			}
			beef, err := transaction.NewBeefFromTransaction(input.tx)
			require.NoError(t, err)
			require.NoError(t, cfg.Storage.InsertOutputs(ctx, pair.Topic, &pair.Txid, []uint32{0}, nil, beef, nil))
			if cell.service == topics.MessageBoxLookupServiceName {
				// Production shares the overlay DB with messagebox. The
				// fixture isolates the lookup DB so its fault leaves the
				// engine store readable.
				key := fmt.Appendf(nil, "beef3:%s", pair.Txid)
				stored, err := db.Get(key, nil)
				require.NoError(t, err)
				require.NoError(t, lookupDB.Put(key, stored, nil))
			}
			owedKey := fmt.Appendf(nil, "owe:%s:%s", pair.Topic, pair.Txid)
			if cell.sweep {
				require.NoError(t, db.Delete(owedKey, nil))
				require.NoError(t, db.Delete(fmt.Appendf(nil, "appl3:%s:%s", pair.Topic, pair.Txid), nil))
				staged, err := cfg.Storage.StageUnappliedPair(storage.UnappliedPair{OwedPair: pair, Vouts: []uint32{0}})
				require.NoError(t, err)
				require.True(t, staged)
			}
			before, err := db.Get(owedKey, nil)
			require.NoError(t, err)

			fault := &transientReadDB{DB: db}
			var identityFaultHits int
			if cell.service == identityTService {
				// Inject the transient at the lookup callback boundary. Closing
				// the shared database would also break owed-record reads.
				// TestIdentityAdmissionClassifiesRawReadError covers classification.
				cfg.BeforeCompletionBoot = func(eng *engine.Engine) {
					service, ok := eng.GetLookupService(cell.service)
					require.True(t, ok)
					eng.RegisterLookupService(cell.service, transientIdentityAdmission{service, &identityFaultHits})
				}
			} else {
				cfg.Storage = storage.NewForBoot(fault)
			}
			if cell.engineKey != "" {
				if cell.name == owedScan {
					fault.key = []byte(cell.engineKey)
				} else {
					fault.key = fmt.Appendf(nil, cell.engineKey, pair.Topic, pair.Txid)
				}
				fault.left = -1
				if cell.name == construction {
					fault.left = 2 // The first owed Get and its fallback Has fail, then reads recover.
				}
			} else if cell.name == namespace {
				require.NoError(t, lookupDB.Close())
			} else if cell.service != identityTService {
				cfg.BeforeCompletionBoot = func(*engine.Engine) { require.NoError(t, lookupDB.Close()) }
			}
			eng, err := v3engine.New(cfg)
			require.NoError(t, err)
			if cell.engineKey != "" {
				require.Positive(t, fault.hits)
			}
			if cell.service == identityTService {
				require.Positive(t, identityFaultHits)
			}
			if cell.name == construction || cell.name == namespace {
				require.False(t, eng.HasLookupService(cell.service))
			}
			assertHeld := func(phase string) {
				t.Helper()
				after, err := db.Get(owedKey, nil)
				assert.NoError(t, err, phase)
				assert.Equal(t, before, after, "%s changed the owed record or B5 streak", phase)
				assert.False(t, cfg.Storage.BeginCompletionClaim(pair.Topic)(), phase)
				count, err := cfg.Storage.AbandonmentCount(pair.Topic)
				require.NoError(t, err)
				assert.Zero(t, count, phase)
			}
			doctor := func() {
				err := v3engine.RepairOverlayCompletion(ctx, eng)
				if cell.name == owedScan {
					require.ErrorIs(t, err, leveldb.ErrClosed)
				} else {
					require.NoError(t, err)
				}
				assertHeld("doctor")
			}
			assertHeld("boot")
			if cell.name == construction {
				pending, err := seedService.PendingIntentCount()
				require.NoError(t, err)
				assert.Equal(t, 1, pending)
			}
			if cell.doctorFirst {
				doctor()
			}
			for attempt := range 8 {
				v3engine.RetryOwedDue(ctx, eng, time.Now().Add(time.Duration(attempt+1)*4*time.Hour))
			}
			assertHeld("eight retries")
			doctor()

			fault.left = 0
			cfg.BeforeCompletionBoot = nil
			if cell.engineKey == "" && cell.service != identityTService {
				cfg.LookupDB = open(lookupPath)
			}
			cfg.Storage = storage.NewForBoot(db)
			if cell.service == identityTService {
				service, err := lookups.NewIdentityLookupService(cfg.Storage, db)
				require.NoError(t, err)
				require.NoError(t, service.RunIdentityEvidencePass(ctx))
				service.RunIdentitySweeps(ctx)
				require.NoError(t, service.RunIdentityConversion(ctx))
				cfg.IdentityLookup = service
			}
			eng, err = v3engine.New(cfg)
			require.NoError(t, err)
			owed, err := cfg.Storage.HasOwed(pair.Topic, &pair.Txid)
			require.NoError(t, err)
			assert.False(t, owed)
			assert.True(t, cfg.Storage.BeginCompletionClaim(pair.Topic)())
			result, err := lookupguard.Lookup(ctx, eng, &lookup.LookupQuestion{Service: cell.service, Query: input.query.body}, 0)
			require.NoError(t, err)
			require.NoError(t, result.CheckPage(ctx))
			assert.NotEmpty(t, result.Answer.Outputs, "completed output must be visible")
			if declaredService != nil {
				pending, err := declaredService.PendingIntentCount()
				require.NoError(t, err)
				assert.Zero(t, pending)
				current, err := declaredService.IsComplete()
				require.NoError(t, err)
				assert.True(t, current)
			}
		})
	}
}
