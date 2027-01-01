package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/headers"
	"github.com/BSVanon/Anvil/internal/overlay/legacyshim"
	"github.com/BSVanon/Anvil/internal/overlay/lookups"
	"github.com/BSVanon/Anvil/internal/overlay/overlaytest"
	"github.com/BSVanon/Anvil/internal/overlay/routeguard"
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

const goldenDeclaredService = "ls_test_tagged"
const goldenDeclaredTopic = "tm_test_tagged"

func bootTestIdentityLookup(t *testing.T, store *storage.Storage, db *leveldb.DB) *lookups.IdentityLookupService {
	t.Helper()
	identity, err := lookups.NewIdentityLookupService(store, db)
	require.NoError(t, err)
	overlaytest.BootIdentityLookup(t, identity)
	return identity
}

func legacyLookupFixtures(t *testing.T) (*Server, func(http.HandlerFunc), func(*routeguard.Guard)) {
	t.Helper()
	dir := t.TempDir()
	index, err := leveldb.OpenFile(filepath.Join(dir, "lookup"), nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = index.Close() })
	store := storage.New(index)
	headerStore, err := headers.NewTestStore(filepath.Join(dir, "headers"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = headerStore.Close() })

	raw, err := os.ReadFile("../overlay/declared/testdata/valid/tm_test_tagged.json")
	require.NoError(t, err)
	var declaration map[string]any
	require.NoError(t, json.Unmarshal(raw, &declaration))
	declaration["lookup"].(map[string]any)["paging"] = map[string]any{
		"limit_field": "limit", "offset_field": "offset", "default": 1, "max": 10,
	}
	raw, err = json.Marshal(declaration)
	require.NoError(t, err)
	declaredDir := filepath.Join(dir, "topics")
	require.NoError(t, os.Mkdir(declaredDir, 0700))
	require.NoError(t, os.WriteFile(filepath.Join(declaredDir, goldenDeclaredTopic+".json"), raw, 0600))

	reg := sidecar.New(dir, nil)
	reg.SetBindingCatalog(sidecar.BindingCatalog{LookupServices: map[string]bool{goldenDeclaredService: true}})
	eng, err := v3engine.New(&v3engine.Config{
		Storage: store, LookupDB: index, HeadersStore: headerStore, DeclaredDir: declaredDir, Sidecars: reg,
		IdentityLookup: bootTestIdentityLookup(t, store, index),
	})
	require.NoError(t, err)
	service, ok := eng.GetLookupService(goldenDeclaredService)
	require.True(t, ok)

	var second string
	for i := range 2 {
		tx := transaction.NewTransaction()
		tx.LockTime = uint32(i + 1)
		lock := script.Script{0x51}
		tag := append(script.Script{0x00, 0x6a, 8}, []byte("test_tag")...)
		tx.AddOutput(&transaction.TransactionOutput{LockingScript: &lock, Satoshis: 1})
		tx.AddOutput(&transaction.TransactionOutput{LockingScript: &tag})
		beef, err := transaction.NewBeefFromTransaction(tx)
		require.NoError(t, err)
		txid := tx.TxID()
		atomic, err := beef.AtomicBytes(txid)
		require.NoError(t, err)
		ctx := context.Background()
		require.NoError(t, store.InsertOutputs(ctx, goldenDeclaredTopic, txid, []uint32{0}, nil, beef, nil))
		require.NoError(t, service.OutputAdmittedByTopic(ctx, &engine.OutputAdmittedByTopic{
			Topic: goldenDeclaredTopic, AtomicBEEF: atomic,
		}))
		require.NoError(t, store.InsertAppliedTransaction(ctx, &overlay.AppliedTransaction{Topic: goldenDeclaredTopic, Txid: txid}))
		suffix := txid.String() + ":0"
		require.NoError(t, index.Put([]byte("lk_uhrp:item:"+suffix), []byte(fmt.Sprintf(`{"content_hash":"abcd","admitted_at":%d}`, i)), nil))
		require.NoError(t, index.Put([]byte("lk_users:item:"+suffix), []byte(fmt.Sprintf(`{"presentation_hash":"abcd","admitted_at":%d}`, i)), nil))
		require.NoError(t, index.Put([]byte("lk_users:pres:abcd:"+suffix), nil, nil))
		second = txid.String() + ".0"
	}

	srv := testServer(t)
	canonical := v3engine.NewHandlers(eng)
	canonical.Register(srv.Mux(), srv.CorsWrap)
	shim := &legacyshim.Shim{Engine: eng, Parsers: legacyshim.BuiltinParsers(), ServiceTopics: legacyshim.BuiltinServiceTopics()}
	shim.ServiceTopics[goldenDeclaredService] = []string{goldenDeclaredTopic}
	shim.Register(srv.Mux(), srv.CorsWrap)
	return srv, func(handler http.HandlerFunc) {
		if handler == nil {
			handler = func(w http.ResponseWriter, r *http.Request) {
				_, _ = fmt.Fprintf(w, `{"outpoints":[%q]}`, second)
			}
		}
		backend := httptest.NewServer(handler)
		t.Cleanup(backend.Close)
		entry := sidecar.DefaultEntry("lookup", backend.URL)
		entry.LookupServices = []string{goldenDeclaredService}
		require.NoError(t, reg.Add(entry))
	}, func(guard *routeguard.Guard) { canonical.Guard, shim.Guard = guard, guard }
}

var legacyLookupQueries = []struct{ service, query string }{
	{"ls_users", `{"presentationHash":"abcd"}`},
	{"ls_uhrp", `{"list":"all"}`},
	{"ls_identity", `{"identityKey":"abcd"}`},
	{"ls_kvstore", `{"key":"example"}`},
	{"ls_messagebox", `{"identityKey":"abcd"}`},
	{"ls_ship", `"findAll"`},
	{"ls_slap", `"findAll"`},
	{goldenDeclaredService, `{"list":"all"}`},
}

func legacyLookupQuestion(service, query string) string {
	return fmt.Sprintf(`{"service":%q,"query":%s}`, service, query)
}

func TestOverlayLegacyLookupGoldens(t *testing.T) {
	srv, bind, _ := legacyLookupFixtures(t)
	hash := sha256.New()
	record := func(label string, w *httptest.ResponseRecorder) {
		t.Helper()
		headers := w.Header().Clone()
		// The three CORS additions are the permitted wire difference from base.
		allow := headers.Get("Access-Control-Allow-Headers")
		expose := headers.Get("Access-Control-Expose-Headers")
		headers.Set("Access-Control-Allow-Headers", strings.ReplaceAll(allow, ", X-Overlay-Want-Complete", ""))
		headers.Set("Access-Control-Expose-Headers", strings.ReplaceAll(expose, ", X-Overlay-Complete, X-Overlay-Total", ""))
		wire, err := json.Marshal(headers)
		require.NoError(t, err)
		body := w.Body.Bytes()
		if w.Header().Get("Content-Type") == "application/octet-stream" && body[0] > 1 {
			// Preserve the ordered output table, then compare decoded
			// independent transactions in a stable order.
			end := 1 + int(body[0])*34 // Vout zero and empty context.
			require.Less(t, end, len(body))
			beef, err := transaction.NewBeefFromBytes(body[end:])
			require.NoError(t, err)
			require.Empty(t, beef.BUMPs)
			txs := make([]string, 0, len(beef.Transactions))
			for _, entry := range beef.Transactions {
				txs = append(txs, hex.EncodeToString(entry.Transaction.Bytes()))
			}
			sort.Strings(txs)
			body = fmt.Appendf(append([]byte(nil), body[:end]...), "|%d|%v", beef.Version, txs)
		}
		fmt.Fprintf(hash, "%s\n%d\n%s\n%x\n", label, w.Code, wire, body)
	}
	for _, tc := range legacyLookupQueries {
		for _, path := range []string{"/lookup", "/overlay/query"} {
			body := legacyLookupQuestion(tc.service, tc.query)
			w := completeRoutePost(srv, path, body, nil)
			require.Equal(t, http.StatusOK, w.Code, "%s %s %s", tc.service, path, w.Body)
			record(tc.service+path, w)
			if path == "/lookup" {
				w = completeRoutePost(srv, path, body, map[string][]string{"x-aggregation": {"yes"}})
				require.Equal(t, http.StatusOK, w.Code, "%s %s", tc.service, w.Body)
				record(tc.service+" binary", w)
			}
		}
	}
	for _, path := range []string{"/lookup", "/overlay/query"} {
		w := completeRoutePost(srv, path, legacyLookupQuestion("ls_identity", `{"attributes":{"name":"sample"}}`), nil)
		require.Equal(t, http.StatusBadRequest, w.Code)
		require.Contains(t, w.Body.String(), `"code":"attributes_unavailable"`)
		record(path+" attributes unavailable", w)

		w = completeRoutePost(srv, path, legacyLookupQuestion("ls_uhrp", `{"list":"all"}`), map[string][]string{"X-Overlay-Cursor": {"1"}})
		require.Equal(t, http.StatusOK, w.Code)
		record(path+" integer page", w)

		w = httptest.NewRecorder()
		srv.Handler().ServeHTTP(w, preflightRequest(http.MethodPost, path, []string{"x-aggregation"}))
		require.Equal(t, http.StatusNoContent, w.Code)
		record(path+" preflight", w)
	}
	bind(nil)
	for _, path := range []string{"/lookup", "/overlay/query"} {
		w := completeRoutePost(srv, path, legacyLookupQuestion(goldenDeclaredService, `{"list":"all"}`), nil)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		record(path+" sidecar", w)
	}
	const base = "e204a0f4dba4c3c70471a8ba999435f7750f5c0b6dab931b0b91a3b098691583"
	require.Equal(t, base, hex.EncodeToString(hash.Sum(nil)))
}

func TestCompleteLookupUnwiredServicesKeepLegacyAnswers(t *testing.T) {
	srv, bind, _ := legacyLookupFixtures(t)
	check := func(service, query string) {
		t.Helper()
		for _, path := range []string{"/lookup", "/overlay/query"} {
			body := legacyLookupQuestion(service, query)
			ordinary := completeRoutePost(srv, path, body, nil)
			opted := completeRoutePost(srv, path, body, map[string][]string{"X-Overlay-Want-Complete": {"1"}})
			require.Equal(t, http.StatusOK, opted.Code, "%s %s", service, opted.Body)
			require.Equal(t, ordinary.Body.String(), opted.Body.String(), "%s %s", service, path)
			require.Equal(t, "false", opted.Header().Get("X-Overlay-Complete"))
			require.Empty(t, opted.Header().Get("X-Overlay-Total"))
		}
	}
	for _, tc := range legacyLookupQueries[1:] {
		if tc.service != goldenDeclaredService {
			check(tc.service, tc.query)
		}
	}
	bind(nil)
	check(goldenDeclaredService, `{"list":"all"}`)
}
