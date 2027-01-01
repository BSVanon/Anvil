package lookups_test

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/federation"
	"github.com/BSVanon/Anvil/internal/overlay/legacyshim"
	"github.com/BSVanon/Anvil/internal/overlay/lookupguard"
	"github.com/BSVanon/Anvil/internal/overlay/lookups"
	"github.com/BSVanon/Anvil/internal/overlay/overlaytest"
	"github.com/BSVanon/Anvil/internal/overlay/topics"
	"github.com/BSVanon/Anvil/internal/overlay/v3engine"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/stretchr/testify/require"
)

var pageWires = []string{"json", "aggregate", "legacy", "json-complete", "binary", "legacy-complete"}

type pageFormulaLookup struct {
	engine.LookupService
	formulas []lookup.LookupFormula
}

func (s pageFormulaLookup) Lookup(context.Context, *lookup.LookupQuestion) (*lookup.LookupAnswer, error) {
	return &lookup.LookupAnswer{Type: lookup.AnswerTypeFormula, Formulas: s.formulas}, nil
}

type pageFilteredLookup struct{ pageFormulaLookup }

func (pageFilteredLookup) LookupHydration() (string, bool) { return topics.IdentityTopicName, true }

func (s pageFilteredLookup) LookupAll(_ context.Context, q *lookup.LookupQuestion) ([]lookup.LookupFormula, int, bool, error) {
	if string(q.Query) != `"enumerate"` {
		return nil, 0, false, lookupguard.ErrCompleteUnsupported
	}
	return s.formulas, len(s.formulas), true, nil
}

type pageHydrationStore struct {
	engine.Storage
	find     func(context.Context, *transaction.Outpoint, *string, *bool, bool) (*engine.Output, error)
	hydrated func()
}

func (s pageHydrationStore) FindOutput(ctx context.Context, op *transaction.Outpoint, topic *string, spent *bool, beef bool) (*engine.Output, error) {
	if s.find != nil {
		return s.find(ctx, op, topic, spent, beef)
	}
	return s.Storage.FindOutput(ctx, op, topic, spent, beef)
}

func (s pageHydrationStore) LoadAncillaryBeef(ctx context.Context, out *engine.Output) error {
	err := s.Storage.LoadAncillaryBeef(ctx, out)
	if s.hydrated != nil {
		s.hydrated()
	}
	return err
}

func pageRoutes(store engine.Storage, services map[string]engine.LookupService, metadata func(*transaction.Outpoint) (json.RawMessage, bool, error)) (*http.ServeMux, *engine.Engine) {
	eng := engine.NewEngine(&engine.Config{Storage: store, LookupServices: services})
	mux := http.NewServeMux()
	mux.HandleFunc("POST /lookup", v3engine.NewHandlers(eng).Lookup)
	shim := &legacyshim.Shim{Engine: eng, Metadata: map[string]func(*transaction.Outpoint) (json.RawMessage, bool, error){}}
	if metadata != nil {
		shim.Metadata[identityService] = metadata
	}
	shim.Register(mux, nil)
	return mux, eng
}

func pageInsert(t *testing.T, f lookups.IdentityServeFixture, tx *transaction.Transaction, topic string) *transaction.Outpoint {
	t.Helper()
	raw, err := tx.BEEF()
	require.NoError(t, err)
	beef, err := transaction.NewBeefFromBytes(raw)
	require.NoError(t, err)
	op := &transaction.Outpoint{Txid: *tx.TxID(), Index: 0}
	require.NoError(t, f.Store.InsertOutputs(t.Context(), topic, &op.Txid, []uint32{0}, nil, beef, nil))
	return op
}

func TestLookupHydrationFilterRoutes(t *testing.T) {
	f := lookups.NewIdentityServeFixture(t)
	const otherTopic = "tm_fixture"
	tx, _, _ := lookups.IdentityServeCertificate(t, 30)
	spent := pageInsert(t, f, tx, topics.IdentityTopicName)
	require.NoError(t, f.Store.MarkUTXOsAsSpent(t.Context(), []*transaction.Outpoint{spent}, topics.IdentityTopicName, &chainhash.Hash{23}))
	pageInsert(t, f, tx, otherTopic)
	tx, _, _ = lookups.IdentityServeCertificate(t, 31)
	other := pageInsert(t, f, tx, otherTopic)
	tx, _, _ = lookups.IdentityServeCertificate(t, 32)
	badKey := pageInsert(t, f, tx, topics.IdentityTopicName)
	tx, _, _ = lookups.IdentityServeCertificate(t, 33)
	good := pageInsert(t, f, tx, topics.IdentityTopicName)
	selected := pageFormulaLookup{formulas: []lookup.LookupFormula{{Outpoint: spent}, {Outpoint: other}, {Outpoint: badKey}}}
	// Deliberately return mismatched records even when the request has a
	// filter, modeling a malformed storage row behind the selected key.
	store := pageHydrationStore{Storage: f.Store, find: func(ctx context.Context, op *transaction.Outpoint, topic *string, spentFilter *bool, beef bool) (*engine.Output, error) {
		if topic != nil {
			require.Equal(t, topics.IdentityTopicName, *topic)
			require.NotNil(t, spentFilter)
			require.False(t, *spentFilter)
			require.True(t, beef)
		}
		switch {
		case topic != nil && *op == *other:
			return f.Store.FindOutput(ctx, op, nil, nil, beef)
		case topic != nil && *op == *badKey:
			return f.Store.FindOutput(ctx, good, topic, spentFilter, beef)
		default:
			return f.Store.FindOutput(ctx, op, topic, spentFilter, beef)
		}
	}}
	mux, _ := pageRoutes(store, map[string]engine.LookupService{"ls_filtered": pageFilteredLookup{selected}}, nil)
	for _, wire := range pageWires {
		for _, query := range []string{"bounded", "enumerate"} {
			t.Run(wire+"/"+query, func(t *testing.T) {
				res := identityRequest(t, mux, wire, "ls_filtered", query, "", false)
				require.Empty(t, identityPoints(t, wire, res))
			})
		}
	}
}

func TestLookupUndeclaredWireGolden(t *testing.T) {
	f := lookups.NewIdentityServeFixture(t)
	trueScript := script.Script{script.OpTRUE}
	tx := overlaytest.SpendingTx(t, &transaction.TransactionOutput{LockingScript: &trueScript, Satoshis: 3})
	op := pageInsert(t, f, tx, "tm_fixture")
	mux, _ := pageRoutes(f.Store, map[string]engine.LookupService{"ls_fixture": pageFormulaLookup{
		formulas: []lookup.LookupFormula{{Outpoint: op}},
	}}, nil)
	goldens := map[string]string{
		"json": "38c5a85100bc4edda46cd0123239c96445db250cf9af1ca5e2e415625c656f6d", "json-complete": "38c5a85100bc4edda46cd0123239c96445db250cf9af1ca5e2e415625c656f6d",
		"binary": "a68d0925ff48d621f30e7701b7d0d9ac07587de4db082349d22b9134a3566a53", "aggregate": "a68d0925ff48d621f30e7701b7d0d9ac07587de4db082349d22b9134a3566a53",
		"legacy": "7f7d5e35930c9fe371b16d94ab53b2c5712392bd89452c3f26449c616c16f8ac", "legacy-complete": "7f7d5e35930c9fe371b16d94ab53b2c5712392bd89452c3f26449c616c16f8ac",
	}
	for _, wire := range pageWires {
		t.Run(wire, func(t *testing.T) {
			res := identityRequest(t, mux, wire, "ls_fixture", struct{}{}, "", false)
			require.Equal(t, []string{op.String()}, identityPoints(t, wire, res))
			require.Equal(t, goldens[wire], fmt.Sprintf("%x", sha256.Sum256(res.Body.Bytes())))
		})
	}
}

func pageHookRoutes(wire string, f lookups.IdentityServeFixture, at int, apply func()) *http.ServeMux {
	store := pageHydrationStore{Storage: f.Store}
	var metadata func(*transaction.Outpoint) (json.RawMessage, bool, error)
	hits := 0
	hook := func() {
		hits++
		if hits == at {
			apply()
		}
	}
	if wire == "legacy" || wire == "legacy-complete" {
		metadata = func(*transaction.Outpoint) (json.RawMessage, bool, error) {
			hook()
			return nil, false, nil
		}
	} else {
		store.hydrated = hook
	}
	mux, _ := pageRoutes(store, map[string]engine.LookupService{identityService: f.Service}, metadata)
	return mux
}

func TestIdentityTerminalPageRoutes(t *testing.T) {
	for _, wire := range pageWires {
		for _, empty := range []bool{false, true} {
			t.Run(wire+"/empty="+strconv.FormatBool(empty), func(t *testing.T) {
				f := lookups.NewIdentityServeFixture(t)
				f.BootLookup(t)
				tx, subject, certifier := lookups.IdentityServeCertificate(t, 40)
				later := f.Admit(t, tx, false)
				// Keep the later record's evidence and give its selector row
				// an older admission time than the indeterminate rows.
				laterKey := []byte("lk_identity:item:" + later.Txid.String() + ":0")
				body, err := f.DB.Get(laterKey, nil)
				require.NoError(t, err)
				var item map[string]json.RawMessage
				require.NoError(t, json.Unmarshal(body, &item))
				item["admitted_at"] = json.RawMessage("0")
				body, err = json.Marshal(item)
				require.NoError(t, err)
				require.NoError(t, f.DB.Put(laterKey, body, nil))
				for i := range 256 {
					ghost := &transaction.Outpoint{Txid: chainhash.Hash{byte(i), 41}}
					f.LegacyRows(t, ghost, subject, certifier, true)
					suffix := ghost.Txid.String() + ":0"
					item["tiebreak"] = json.RawMessage(fmt.Sprintf("%q", suffix))
					body, err := json.Marshal(item)
					require.NoError(t, err)
					require.NoError(t, f.DB.Put([]byte("lk_identity:item:"+suffix), body, nil))
				}
				tx, _, _ = lookups.IdentityServeCertificate(t, 42)
				survivor := f.Admit(t, tx, false)
				tx, _, _ = lookups.IdentityServeCertificate(t, 43)
				removed := f.Admit(t, tx, false)
				spent := []*transaction.Outpoint{removed}
				var want []string
				if empty {
					spent = append(spent, survivor)
				} else {
					want = []string{survivor.String()}
				}
				opens := 0
				f.ObserveSnapshots(t, func() { opens++ })
				mux := pageHookRoutes(wire, f, 2, func() {
					require.Equal(t, 1, opens, "the spend runs after the selection snapshot")
					require.NoError(t, f.Store.MarkUTXOsAsSpent(t.Context(), spent, topics.IdentityTopicName, &chainhash.Hash{44}))
				})
				q := topics.IdentityLookupQuery{IdentityKey: subject}
				first := identityRequest(t, mux, wire, identityService, q, "", false)
				require.Equal(t, want, identityPoints(t, wire, first))
				require.Equal(t, 2, opens, "the page uses one additional snapshot")
				require.Equal(t, "true", first.Header().Get(lookupguard.TruncatedHeader))
				require.Equal(t, "258", first.Header().Get(lookupguard.CursorHeader))
				if wire == "binary" || wire == "legacy-complete" || wire == "json-complete" {
					require.Equal(t, "false", first.Header().Get(lookupguard.CompleteHeader))
				}
				second := identityRequest(t, mux, wire, identityService, q, "258", false)
				require.Equal(t, []string{later.String()}, identityPoints(t, wire, second))
				require.Empty(t, second.Header().Get(lookupguard.TruncatedHeader))
			})
		}
	}
}

func TestIdentityTerminalRefusalRoutes(t *testing.T) {
	for _, wire := range pageWires {
		for _, latch := range []bool{true, false} {
			t.Run(wire+"/latch="+strconv.FormatBool(latch), func(t *testing.T) {
				f := lookups.NewIdentityServeFixture(t)
				f.BootLookup(t)
				tx, subject, _ := lookups.IdentityServeCertificate(t, 46)
				point := f.Admit(t, tx, false)
				tx, _, _ = lookups.IdentityServeCertificate(t, 47)
				f.Admit(t, tx, false)
				mux := pageHookRoutes(wire, f, 2, func() {
					if latch {
						f.CloseEvidenceLatch()
					} else {
						f.FailSnapshotRead(t, "lk_identity:v2:wth:"+point.Txid.String()+":0")
					}
				})
				res := identityRequest(t, mux, wire, identityService, topics.IdentityLookupQuery{IdentityKey: subject}, "", false)
				if latch {
					require.Equal(t, http.StatusServiceUnavailable, res.Code)
					require.Equal(t, "3", res.Header().Get("Retry-After"))
					assertIdentityRouteError(t, wire, res, "lookup service temporarily unavailable")
				} else {
					require.Equal(t, http.StatusBadRequest, res.Code)
					assertIdentityRouteError(t, wire, res, "lookup failed")
				}
				require.Empty(t, res.Header().Get(lookupguard.CompleteHeader))
				require.Empty(t, res.Header().Get(lookupguard.TruncatedHeader))
			})
		}
	}
}

func TestIdentityLookupOutputBatchBeforeCallback(t *testing.T) {
	f := lookups.NewIdentityServeFixture(t)
	f.BootLookup(t)
	tx, subject, _ := lookups.IdentityServeCertificate(t, 48)
	first := f.Admit(t, tx, false)
	require.NoError(t, f.Store.MarkUTXOsAsSpent(t.Context(), []*transaction.Outpoint{first}, topics.IdentityTopicName, &chainhash.Hash{49}))
	id, err := f.DB.Get([]byte("lk_identity:v2:rid:"+first.Txid.String()+":0"), nil)
	require.NoError(t, err)
	_, err = f.DB.Get(append([]byte("lk_identity:v2:rgone:"), id...), nil)
	require.NoError(t, err)
	sibling := pageInsert(t, f, lookups.IdentityServeCopy(t, tx, 3), topics.IdentityTopicName)
	topic, spent := topics.IdentityTopicName, false
	written, err := f.Store.FindOutput(t.Context(), sibling, &topic, &spent, false)
	require.NoError(t, err)
	require.NotNil(t, written, "the output batch already published the sibling")
	mux := identityRoutes(f)
	for _, wire := range pageWires {
		for _, q := range []topics.IdentityLookupQuery{{Outpoint: sibling.String()}, {IdentityKey: subject}} {
			res := identityRequest(t, mux, wire, identityService, q, "", false)
			require.Empty(t, identityPoints(t, wire, res), wire)
		}
	}
}

type pageAlternateEngine struct {
	*engine.Engine
	called bool
}

func (e *pageAlternateEngine) Lookup(ctx context.Context, q *lookup.LookupQuestion) (*lookup.LookupAnswer, error) {
	e.called = true
	return e.Engine.Lookup(ctx, q)
}

func TestIdentityRawLookupRefused(t *testing.T) {
	f := lookups.NewIdentityServeFixture(t)
	f.BootLookup(t)
	tx, subject, _ := lookups.IdentityServeCertificate(t, 50)
	point := f.Admit(t, tx, false)
	mux, eng := pageRoutes(f.Store, map[string]engine.LookupService{identityService: f.Service}, nil)
	q := topics.IdentityLookupQuery{IdentityKey: subject}
	body, err := json.Marshal(q)
	require.NoError(t, err)
	answer, err := eng.Lookup(t.Context(), &lookup.LookupQuestion{Service: identityService, Query: body})
	t.Run("raw-engine", func(t *testing.T) {
		require.EqualError(t, err, "lookup requires guarded serving")
		require.Nil(t, answer)
	})
	t.Run("discovery-adapter", func(t *testing.T) {
		inner := pageFormulaLookup{formulas: []lookup.LookupFormula{{Outpoint: point}}}
		discovery := federation.NewSHIPFormulaLookup(inner, nil)
		answer, err := discovery.Lookup(t.Context(), &lookup.LookupQuestion{Service: identityService, Query: body})
		require.EqualError(t, err, "lookup requires guarded serving")
		require.Nil(t, answer)
	})
	t.Run("guarded", func(t *testing.T) {
		require.Equal(t, []string{point.String()}, identityPoints(t, "json", identityRequest(t, mux, "json", identityService, q, "", false)))
	})
	alternate := &pageAlternateEngine{Engine: eng}
	shim := &legacyshim.Shim{Engine: alternate}
	legacy := http.NewServeMux()
	shim.Register(legacy, nil)
	for _, wire := range []string{"legacy", "legacy-complete"} {
		t.Run(wire, func(t *testing.T) {
			alternate.called = false
			res := identityRequest(t, legacy, wire, identityService, q, "", false)
			require.Equal(t, http.StatusBadRequest, res.Code)
			require.JSONEq(t, `{"error":"lookup requires guarded serving","code":"guarded_lookup_required"}`, res.Body.String())
			require.False(t, alternate.called)
		})
	}
}
