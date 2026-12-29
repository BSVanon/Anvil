package legacyshim_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/overlay/legacyshim"
	"github.com/BSVanon/Anvil/internal/overlay/lookupguard"
	"github.com/BSVanon/Anvil/internal/overlay/lookups"
	"github.com/BSVanon/Anvil/internal/overlay/topics"
	"github.com/BSVanon/Anvil/internal/overlay/v3engine"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/util"
	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/storage"
)

const transportServiceName = "ls_transport_fixture"

type transportLookup struct {
	engine.LookupService
	run func(context.Context, *lookup.LookupQuestion) (*lookup.LookupAnswer, error)
}

func (s transportLookup) Lookup(ctx context.Context, question *lookup.LookupQuestion) (*lookup.LookupAnswer, error) {
	return s.run(ctx, question)
}

type transportStore struct {
	engine.Storage
	beefs map[transaction.Outpoint]*transaction.Beef
}

func (s *transportStore) FindOutput(_ context.Context, op *transaction.Outpoint, _ *string, _ *bool, _ bool) (*engine.Output, error) {
	beef := s.beefs[*op]
	if beef == nil {
		return nil, engine.ErrNotFound
	}
	return &engine.Output{Outpoint: *op, Beef: beef}, nil
}

func (*transportStore) LoadAncillaryBeef(context.Context, *engine.Output) error { return nil }

func (s *transportStore) add(t *testing.T, number, scriptSize int) *transaction.Outpoint {
	t.Helper()
	tx := transaction.NewTransaction()
	tx.LockTime = uint32(number)
	lock := script.Script(bytes.Repeat([]byte{script.OpTRUE}, scriptSize))
	tx.AddOutput(&transaction.TransactionOutput{LockingScript: &lock, Satoshis: 1})
	op := transaction.Outpoint{Txid: *tx.TxID()}
	beef, err := transaction.NewBeefFromTransaction(tx)
	require.NoError(t, err)
	s.beefs[op] = beef
	return &op
}

func newTransportEngine() (*engine.Engine, *transportStore) {
	store := &transportStore{beefs: make(map[transaction.Outpoint]*transaction.Beef)}
	return engine.NewEngine(&engine.Config{Storage: store}), store
}

func registerTransportFormulas(eng *engine.Engine, selected []*transaction.Outpoint, paged bool) {
	eng.RegisterLookupService(transportServiceName, transportLookup{run: func(ctx context.Context, _ *lookup.LookupQuestion) (*lookup.LookupAnswer, error) {
		answer := &lookup.LookupAnswer{Type: lookup.AnswerTypeFormula}
		var pager *lookupguard.Pager
		if paged {
			pager = lookupguard.NewPager(ctx)
		}
		for _, op := range selected {
			if paged {
				take, stop := pager.Take()
				if stop {
					break
				}
				if !take {
					continue
				}
			}
			answer.Formulas = append(answer.Formulas, lookup.LookupFormula{Outpoint: op})
		}
		return answer, nil
	}})
}

type transportRoute struct {
	name   string
	path   string
	binary bool
	handle http.HandlerFunc
}

func transportRoutes(eng *engine.Engine, shim *legacyshim.Shim) []transportRoute {
	h := v3engine.NewHandlers(eng)
	return []transportRoute{
		{name: "json", path: "/lookup", handle: h.Lookup},
		{name: "binary", path: "/lookup", binary: true, handle: h.Lookup},
		{name: "legacy", path: "/overlay/query", handle: shim.Query},
	}
}

func (route transportRoute) post(question, cursor string, complete bool) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, route.path, strings.NewReader(question))
	if cursor != "" {
		r.Header.Set(lookupguard.CursorHeader, cursor)
	}
	if complete {
		r.Header.Set(lookupguard.WantCompleteHeader, "1")
	}
	if route.binary {
		r.Header.Set("x-aggregation", "yes")
	}
	w := httptest.NewRecorder()
	route.handle(w, r)
	return w
}

func transportQuestion(query string) string {
	return fmt.Sprintf(`{"service":%q,"query":%s}`, transportServiceName, query)
}

func transportOutputs(t *testing.T, w *httptest.ResponseRecorder) []string {
	t.Helper()
	require.Equal(t, http.StatusOK, w.Code)
	var got []string
	if w.Header().Get("Content-Type") == "application/octet-stream" {
		r := bytes.NewReader(w.Body.Bytes())
		var count util.VarInt
		_, err := count.ReadFrom(r)
		require.NoError(t, err)
		for range count {
			var id [32]byte
			_, err := io.ReadFull(r, id[:])
			require.NoError(t, err)
			var vout, contextSize util.VarInt
			_, err = vout.ReadFrom(r)
			require.NoError(t, err)
			_, err = contextSize.ReadFrom(r)
			require.NoError(t, err)
			require.Zero(t, contextSize)
			got = append(got, fmt.Sprintf("%x.%d", id, vout))
		}
		if count > 0 {
			payload, err := io.ReadAll(r)
			require.NoError(t, err)
			beef, err := transaction.NewBeefFromBytes(payload)
			require.NoError(t, err)
			for _, key := range got {
				id, _, _ := strings.Cut(key, ".")
				txid, err := chainhash.NewHashFromHex(id)
				require.NoError(t, err)
				require.NotNil(t, beef.FindTransactionForSigningByHash(txid))
			}
		}
		return got
	}
	var answer struct {
		Outputs []struct {
			Beef        []byte
			OutputIndex uint32
			Txid        string
			Vout        uint32
		}
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &answer))
	for _, output := range answer.Outputs {
		id, vout := output.Txid, output.Vout
		if id == "" {
			_, txid, err := transaction.NewBeefFromAtomicBytes(output.Beef)
			require.NoError(t, err)
			id, vout = txid.String(), output.OutputIndex
		}
		got = append(got, fmt.Sprintf("%s.%d", id, vout))
	}
	return got
}

func requireTransportContinuation(t *testing.T, route transportRoute, question, start, next string, first, rest []string) {
	t.Helper()
	page := route.post(question, start, false)
	require.Equal(t, first, transportOutputs(t, page))
	require.Equal(t, "true", page.Header().Get(lookupguard.TruncatedHeader))
	cursor := page.Header().Get(lookupguard.CursorHeader)
	require.Equal(t, next, cursor)

	last := route.post(question, cursor, false)
	require.Equal(t, rest, transportOutputs(t, last))
	require.Empty(t, last.Header().Get(lookupguard.TruncatedHeader))
	require.Empty(t, last.Header().Get(lookupguard.CursorHeader))
}

func TestLookupTransportEmptyCountPageContinues(t *testing.T) {
	eng, store := newTransportEngine()
	first, last := store.add(t, 1, 1), store.add(t, 2, 1)
	selected := make([]*transaction.Outpoint, 10_000, 10_002)
	for i := range selected {
		selected[i] = &transaction.Outpoint{Index: uint32(i)}
	}
	registerTransportFormulas(eng, append(selected, first, last), true)
	for _, route := range transportRoutes(eng, &legacyshim.Shim{Engine: eng}) {
		t.Run(route.name, func(t *testing.T) {
			requireTransportContinuation(t, route, transportQuestion("{}"), "", "10000", nil, []string{first.String(), last.String()})
		})
	}
}

func TestLookupTransportByteStopAfterMissingFormula(t *testing.T) {
	for _, name := range []string{"binary", "legacy"} {
		t.Run(name, func(t *testing.T) {
			eng, store := newTransportEngine()
			shim := &legacyshim.Shim{Engine: eng}
			scriptSize := 5 << 20
			if name == "legacy" {
				// Keep the BEEF small so the legacy metadata, rather than
				// canonical hydration, is what fills the response.
				scriptSize = 1
			}
			first, second, last := store.add(t, 1, scriptSize), store.add(t, 2, scriptSize), store.add(t, 3, 1)
			if name == "legacy" {
				metadata := json.RawMessage(`"` + strings.Repeat("x", 5<<20) + `"`)
				shim.Metadata = map[string]func(*transaction.Outpoint) (json.RawMessage, bool, error){
					transportServiceName: func(op *transaction.Outpoint) (json.RawMessage, bool, error) {
						return metadata, *op == *first || *op == *second, nil
					},
				}
			}
			registerTransportFormulas(eng, []*transaction.Outpoint{{}, first, second, last}, false)
			for _, route := range transportRoutes(eng, shim) {
				if route.name == name {
					requireTransportContinuation(t, route, transportQuestion("{}"), "", "2", []string{first.String()}, []string{second.String(), last.String()})
				}
			}
		})
	}
}

func TestLookupTransportDirectOutputsKeepAbsoluteCursor(t *testing.T) {
	eng, store := newTransportEngine()
	before := store.add(t, 0, 1)
	first, second := store.add(t, 1, 5<<20), store.add(t, 2, 5<<20)
	selected := make([]*lookup.OutputListItem, 100, 102)
	beef, err := store.beefs[*before].AtomicBytes(&before.Txid)
	require.NoError(t, err)
	for i := range selected {
		selected[i] = &lookup.OutputListItem{Beef: beef}
	}
	for _, op := range []*transaction.Outpoint{first, second} {
		beef, err := store.beefs[*op].AtomicBytes(&op.Txid)
		require.NoError(t, err)
		selected = append(selected, &lookup.OutputListItem{Beef: beef})
	}
	eng.RegisterLookupService(transportServiceName, transportLookup{run: func(ctx context.Context, _ *lookup.LookupQuestion) (*lookup.LookupAnswer, error) {
		pager := lookupguard.NewPager(ctx)
		answer := &lookup.LookupAnswer{Type: lookup.AnswerTypeOutputList}
		for _, item := range selected {
			take, stop := pager.Take()
			if stop {
				break
			}
			if take {
				answer.Outputs = append(answer.Outputs, item)
			}
		}
		return answer, nil
	}})
	for _, route := range transportRoutes(eng, &legacyshim.Shim{Engine: eng}) {
		t.Run(route.name, func(t *testing.T) {
			requireTransportContinuation(t, route, transportQuestion("{}"), "100", "101", []string{first.String()}, []string{second.String()})
		})
	}
}

func TestLookupTransportUHRPExpiryKeepsTakenPosition(t *testing.T) {
	eng, store := newTransportEngine()
	db, err := leveldb.Open(storage.NewMemStorage(), nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	eng.RegisterLookupService(topics.UHRPLookupServiceName, lookups.NewUHRPLookupService(db))

	hash := strings.Repeat("a", 64)
	batch := new(leveldb.Batch)
	add := func(id string, expiry int64) {
		batch.Put([]byte("lk_uhrp:hash:"+hash+":"+id+":0"), nil)
		batch.Put([]byte("lk_uhrp:item:"+id+":0"), []byte(fmt.Sprintf(
			`{"content_hash":%q,"brc26":true,"expiry":%d}`, hash, expiry)))
	}
	for i := range 101 {
		add(fmt.Sprintf("%064x", i), 1)
	}
	first, second := store.add(t, 1, 5<<20), store.add(t, 2, 5<<20)
	if first.Txid.String() > second.Txid.String() {
		first, second = second, first
	}
	require.Greater(t, first.Txid.String(), fmt.Sprintf("%064x", 100))
	for _, op := range []*transaction.Outpoint{first, second} {
		add(op.Txid.String(), time.Now().Add(time.Hour).Unix())
	}
	require.NoError(t, db.Write(batch, nil))

	question := fmt.Sprintf(`{"service":%q,"query":{"content_hash":%q}}`, topics.UHRPLookupServiceName, hash)
	for _, route := range transportRoutes(eng, &legacyshim.Shim{Engine: eng}) {
		t.Run(route.name, func(t *testing.T) {
			requireTransportContinuation(t, route, question, strconv.Itoa(100), "102", []string{first.String()}, []string{second.String()})
		})
	}
}
