package api

import (
	"bytes"
	"crypto/sha256"
	_ "embed"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/headers"
	"github.com/BSVanon/Anvil/internal/overlay/gaspstatus"
	"github.com/BSVanon/Anvil/internal/overlay/health"
	"github.com/BSVanon/Anvil/internal/overlay/legacyshim"
	"github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/BSVanon/Anvil/internal/overlay/v3engine"
	"github.com/BSVanon/Anvil/internal/sidecar"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb"
)

//go:embed testdata/declared_holder.json
var holderDeclaration []byte

const holderTopic = "tm_wallet_holder"
const holderService = "ls_wallet_holder"

var declaredCompleteHeaders = map[string][]string{"X-Overlay-Want-Complete": {"1"}}

var declaredWires = []struct {
	name, path string
	binary     bool
}{
	{"json", "/lookup", false},
	{"binary", "/lookup", true},
	{"shim", "/overlay/query", false},
}

type declaredCompleteFixture struct {
	eng       *engine.Engine
	srv       *Server
	shim      *legacyshim.Shim
	index     *leveldb.DB
	store     *storage.Storage
	reg       *sidecar.Registry
	namespace string
	head      *headers.Store
}

func declaredCompleteSetup(t *testing.T, dir, topic, service string, raw []byte, openLookup ...func(string) (*leveldb.DB, error)) declaredCompleteFixture {
	t.Helper()
	t.Cleanup(health.Default.Reset)
	open := func(path string) (*leveldb.DB, error) { return leveldb.OpenFile(path, nil) }
	if len(openLookup) > 0 {
		open = openLookup[0]
	}
	index, err := open(filepath.Join(dir, "lookup"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, index.Close()) })
	outputs, err := leveldb.OpenFile(filepath.Join(dir, "outputs"), nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, outputs.Close()) })
	store := storage.New(outputs)
	headerStore, err := headers.NewTestStore(filepath.Join(dir, "headers"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, headerStore.Close()) })
	declarations := filepath.Join(dir, "topics")
	require.NoError(t, os.MkdirAll(declarations, 0700))
	require.NoError(t, os.WriteFile(filepath.Join(declarations, topic+".json"), raw, 0600))
	reg := sidecar.New(dir, nil)
	reg.SetBindingCatalog(sidecar.BindingCatalog{LookupServices: map[string]bool{service: true}})
	eng, err := v3engine.New(&v3engine.Config{
		Storage: store, LookupDB: index, HeadersStore: headerStore, DeclaredDir: declarations,
		BuiltinTopics: []string{}, Sidecars: reg,
	})
	require.NoError(t, err)
	_, ok := eng.GetLookupService(service)
	require.True(t, ok)
	srv, shim := declaredCompleteRoutes(t, eng, topic, service)
	return declaredCompleteFixture{eng, srv, shim, index, store, reg, v3engine.DeclaredNamespace(topic, fmt.Sprintf("%x", sha256.Sum256(raw))), headerStore}
}

func declaredCompleteRoutes(t *testing.T, eng *engine.Engine, topic, service string) (*Server, *legacyshim.Shim) {
	t.Helper()
	srv := testServer(t)
	canonical := v3engine.NewHandlers(eng)
	shim := &legacyshim.Shim{Engine: eng, ServiceTopics: map[string][]string{service: {topic}}}
	tracker := gaspstatus.New(60)
	tracker.MarkEnabled()
	tracker.RecordTopicSuccess(topic)
	readiness := &gaspstatus.LookupReadiness{Tracker: tracker, ServiceTopics: shim.ServiceTopics}
	canonical.TopicSync, shim.TopicSync = readiness, readiness
	canonical.Register(srv.Mux(), srv.CorsWrap)
	shim.Register(srv.Mux(), srv.CorsWrap)
	return srv, shim
}

func (f declaredCompleteFixture) insert(t *testing.T, topic, service string, tx *transaction.Transaction, notify bool) {
	t.Helper()
	beef, err := transaction.NewBeefFromTransaction(tx)
	require.NoError(t, err)
	require.NoError(t, f.store.InsertOutputs(t.Context(), topic, tx.TxID(), []uint32{0}, nil, beef, nil))
	if notify {
		atomic, err := beef.AtomicBytes(tx.TxID())
		require.NoError(t, err)
		svc, _ := f.eng.GetLookupService(service)
		require.NoError(t, svc.OutputAdmittedByTopic(t.Context(), &engine.OutputAdmittedByTopic{Topic: topic, AtomicBEEF: atomic}))
	}
	require.NoError(t, f.store.InsertAppliedTransaction(t.Context(), &overlay.AppliedTransaction{Topic: topic, Txid: tx.TxID()}))
}

func (f declaredCompleteFixture) check(t *testing.T, question, complete, total string, check func(string, []byte)) {
	t.Helper()
	for _, wire := range declaredWires {
		t.Run(wire.name, func(t *testing.T) {
			h := declaredCompleteHeaders
			if wire.binary {
				h = map[string][]string{"X-Overlay-Want-Complete": {"1"}, "x-aggregation": {"yes"}}
			}
			w := completeRoutePost(f.srv, wire.path, question, h)
			require.Equal(t, http.StatusOK, w.Code, w.Body.String())
			require.Equal(t, "true", w.Header().Get(gaspstatus.TopicSyncDoneHeader))
			require.Equal(t, complete, w.Header().Get("X-Overlay-Complete"))
			require.Equal(t, total, w.Header().Get("X-Overlay-Total"))
			if wire.binary {
				require.Equal(t, "application/octet-stream", w.Header().Get("Content-Type"))
			}
			if check != nil {
				check(wire.name, w.Body.Bytes())
			}
		})
	}
}

func TestCompleteDeclaredHolder(t *testing.T) {
	require.Equal(t, "ad02d88f40022a288c6dc16cbcb1947f16580f5be1fbb63b12c78c33475bfacc",
		fmt.Sprintf("%x", sha256.Sum256(holderDeclaration)))
	f := declaredCompleteSetup(t, t.TempDir(), holderTopic, holderService, holderDeclaration)
	const owner = "0279be667ef9dcbbac55a06295ce870b07029bfcdb2dce28d959f2815b16f81798"
	tag := bytes.Repeat([]byte{0x42}, 32)
	query := legacyLookupQuestion(holderService, fmt.Sprintf(`{"tag":"%x","owner_key":%q}`, tag, owner))
	pubkey := []byte{2, 121, 190, 102, 126, 249, 220, 187, 172, 85, 160, 98, 149, 206, 135, 11, 7, 2, 155, 252, 219, 45, 206, 40, 217, 89, 242, 129, 91, 22, 248, 23, 152}
	var expected []string
	for i := range 3 {
		lock := script.Script{}
		require.NoError(t, lock.AppendPushData(pubkey))
		lock = append(lock, script.OpCHECKSIG)
		for _, field := range [][]byte{[]byte("holder.v1"), tag, {byte(i + 1)}, bytes.Repeat([]byte{0x12}, 48), bytes.Repeat([]byte{0x13}, 32)} {
			require.NoError(t, lock.AppendPushData(field))
		}
		lock = append(lock, script.Op2DROP, script.Op2DROP, script.OpDROP)
		tx := transaction.NewTransaction()
		tx.LockTime = uint32(i + 1)
		tx.AddOutput(&transaction.TransactionOutput{LockingScript: &lock, Satoshis: 1})
		f.insert(t, holderTopic, holderService, tx, true)
		if i == 0 {
			op := &transaction.Outpoint{Txid: *tx.TxID()}
			spender := *tx.TxID()
			spender[0] ^= 1
			require.NoError(t, f.store.MarkUTXOsAsSpent(t.Context(), []*transaction.Outpoint{op}, holderTopic, &spender))
			topic := holderTopic
			stored, err := f.store.FindOutput(t.Context(), op, &topic, nil, false)
			require.NoError(t, err)
			require.True(t, stored.Spent)
			svc, _ := f.eng.GetLookupService(holderService)
			require.NoError(t, svc.OutputSpent(t.Context(), &engine.OutputSpent{Topic: holderTopic, Outpoint: op}))
		}
		expected = append(expected, tx.TxID().String())
	}
	// The records were inserted oldest first. Distinct persisted admission
	// times make the check independent of wall-clock resolution.
	for i, txid := range expected {
		key := []byte(f.namespace + "\x00p:" + txid + ":0")
		raw, err := f.index.Get(key, nil)
		require.NoError(t, err)
		var row map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(raw, &row))
		row["admitted_at"] = json.RawMessage(fmt.Sprint(i + 1))
		raw, err = json.Marshal(row)
		require.NoError(t, err)
		require.NoError(t, f.index.Put(key, raw, nil))
	}
	f.check(t, query, "true", "3", func(wire string, body []byte) {
		require.Equal(t, expected, declaredAnswerIDs(t, wire, body))
	})
	require.NoError(t, f.index.Put([]byte(f.namespace+"\x00d"), []byte{1}, nil))
	t.Run("dirty", func(t *testing.T) { f.check(t, query, "false", "3", nil) })
}

func declaredAnswerIDs(t *testing.T, wire string, body []byte) []string {
	t.Helper()
	var ids []string
	if wire == "binary" {
		require.GreaterOrEqual(t, len(body), 1)
		count := int(body[0])
		require.Less(t, count, 253)
		require.GreaterOrEqual(t, len(body), 1+34*count)
		for i := range count {
			ids = append(ids, fmt.Sprintf("%x", body[1+34*i:33+34*i]))
		}
		return ids
	}
	var answer struct {
		Outputs []struct {
			Txid string
			Beef []byte
		}
	}
	require.NoError(t, json.Unmarshal(body, &answer))
	for _, row := range answer.Outputs {
		if wire == "json" {
			_, _, id, err := transaction.ParseBeef(row.Beef)
			require.NoError(t, err)
			ids = append(ids, id.String())
		} else {
			ids = append(ids, row.Txid)
		}
	}
	return ids
}

func TestCompleteDeclaredCustomPagingRefusals(t *testing.T) {
	raw, err := os.ReadFile("../overlay/declared/testdata/valid/tm_test_tagged.json")
	require.NoError(t, err)
	var declaration map[string]any
	require.NoError(t, json.Unmarshal(raw, &declaration))
	declaration["member_match"] = "case_fold"
	declaration["lookup"].(map[string]any)["paging"] = map[string]any{
		"limit_field": "pageSize", "offset_field": "skipRows", "default": 1, "max": 10,
	}
	raw, err = json.Marshal(declaration)
	require.NoError(t, err)
	f := declaredCompleteSetup(t, t.TempDir(), goldenDeclaredTopic, goldenDeclaredService, raw)
	var logs bytes.Buffer
	original := slog.Default()
	t.Cleanup(func() { slog.SetDefault(original) })
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	const secret = "private-declared-paging-value"
	for _, query := range []string{
		`{"list":"all","pageSize":"` + secret + `"}`,
		`{"list":"all","SKIPROWS":null}`,
		`{"list":"all","PAGESIZE":null}`,
	} {
		for _, path := range []string{"/lookup", "/overlay/query"} {
			w := completeRoutePost(f.srv, path, legacyLookupQuestion(goldenDeclaredService, query), declaredCompleteHeaders)
			require.Equal(t, 400, w.Code)
			var response struct{ Code, Error, Message string }
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &response))
			require.Equal(t, "paging_conflict", response.Code)
			require.Equal(t, "paging members cannot be used with complete lookup", response.Error+response.Message)
			require.Empty(t, w.Header().Get("X-Overlay-Complete"))
			require.Empty(t, w.Header().Get("X-Overlay-Total"))
			require.False(t, strings.Contains(w.Body.String()+fmt.Sprint(w.Header())+logs.String(), secret))
		}
	}
}

func TestCompleteDeclaredDefaultWindow(t *testing.T) {
	srv, _, _ := legacyLookupFixtures(t)
	query := legacyLookupQuestion(goldenDeclaredService, `{"list":"all"}`)
	for _, path := range []string{"/lookup", "/overlay/query"} {
		t.Run(path, func(t *testing.T) {
			ordinary := completeRoutePost(srv, path, query, nil)
			require.Equal(t, http.StatusOK, ordinary.Code)
			require.Empty(t, ordinary.Header().Get("X-Overlay-Complete"))
			var legacy struct{ Outputs []json.RawMessage }
			require.NoError(t, json.Unmarshal(ordinary.Body.Bytes(), &legacy))
			require.Len(t, legacy.Outputs, 1)

			complete := completeRoutePost(srv, path, query, declaredCompleteHeaders)
			require.Equal(t, http.StatusOK, complete.Code)
			require.Equal(t, "true", complete.Header().Get("X-Overlay-Complete"))
			require.Equal(t, "2", complete.Header().Get("X-Overlay-Total"))
			var all struct{ Outputs []json.RawMessage }
			require.NoError(t, json.Unmarshal(complete.Body.Bytes(), &all))
			require.Len(t, all.Outputs, 2)
			require.JSONEq(t, string(legacy.Outputs[0]), string(all.Outputs[0]))
		})
	}
}
