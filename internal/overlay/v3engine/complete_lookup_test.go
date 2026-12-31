package v3engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/gaspstatus"
	"github.com/BSVanon/Anvil/internal/overlay/peerhygiene"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/syndtr/goleveldb/leveldb"
)

type completeFixtureStore struct {
	engine.Storage
	beefs map[transaction.Outpoint]*transaction.Beef
	calls int
}

func (s *completeFixtureStore) FindOutput(_ context.Context, op *transaction.Outpoint, _ *string, _ *bool, _ bool) (*engine.Output, error) {
	s.calls++
	beef := s.beefs[*op]
	if beef == nil {
		return nil, engine.ErrNotFound
	}
	return &engine.Output{Outpoint: *op, Beef: beef}, nil
}

func (*completeFixtureStore) LoadAncillaryBeef(context.Context, *engine.Output) error { return nil }

func completeFixtureOutput(t *testing.T, number, scriptSize int) (transaction.Outpoint, *transaction.Beef) {
	t.Helper()
	tx := transaction.NewTransaction()
	tx.LockTime = uint32(number)
	lock := script.Script(bytes.Repeat([]byte{0x51}, scriptSize))
	tx.AddOutput(&transaction.TransactionOutput{LockingScript: &lock, Satoshis: 1})
	beef, err := transaction.NewBeefFromTransaction(tx)
	if err != nil {
		t.Fatal(err)
	}
	return transaction.Outpoint{Txid: *tx.TxID()}, beef
}

func addCompleteFixture(batch *leveldb.Batch, op transaction.Outpoint, admitted int) {
	suffix := fmt.Sprintf("%s:%d", op.Txid.String(), op.Index)
	batch.Put([]byte("lk_users:item:"+suffix), []byte(fmt.Sprintf(`{"presentation_hash":"abcd","recovery_hash":"beef","admitted_at":%d}`, admitted+1)))
	batch.Put([]byte("lk_users:pres:abcd:"+suffix), nil)
	batch.Put([]byte("lk_users:rec:beef:"+suffix), nil)
}

func completeLookupRequest(h *Handlers, query string, binary bool, want ...string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/lookup", strings.NewReader(query))
	for _, value := range want {
		req.Header.Add("X-Overlay-Want-Complete", value)
	}
	if binary {
		req.Header.Set("x-aggregation", "yes")
	}
	w := httptest.NewRecorder()
	h.Lookup(w, req)
	return w
}

func assertComplete(t *testing.T, w *httptest.ResponseRecorder, total int, complete bool) {
	t.Helper()
	if w.Code != http.StatusOK || w.Header().Get("X-Overlay-Total") != strconv.Itoa(total) ||
		w.Header().Get("X-Overlay-Complete") != strconv.FormatBool(complete) ||
		w.Header().Get("X-Overlay-Cursor") != "" || w.Header().Get("X-Overlay-Truncated") != "" {
		t.Fatalf("HTTP %d, size %d, headers %v", w.Code, w.Body.Len(), w.Header())
	}
}

func TestCompleteLookupUMPPopulations(t *testing.T) {
	for _, n := range []int{0, 1, 250, 2500, 10001} {
		t.Run(strconv.Itoa(n), func(t *testing.T) {
			eng, db := newTestEngine(t)
			store := &completeFixtureStore{beefs: make(map[transaction.Outpoint]*transaction.Beef)}
			eng.Storage = store
			batch := new(leveldb.Batch)
			want := make([]transaction.Outpoint, n)
			for i := n - 1; i >= 0; i-- {
				op, beef := completeFixtureOutput(t, i, 1)
				addCompleteFixture(batch, op, i)
				store.beefs[op] = beef
				want[i] = op
			}
			if err := db.Write(batch, nil); err != nil {
				t.Fatal(err)
			}
			h := NewHandlers(eng)
			h.SyncStatus = func() gaspstatus.Snapshot { return gaspstatus.Snapshot{Enabled: true} }
			for _, selector := range []struct{ field, hash string }{{"presentationHash", "abcd"}, {"recoveryHash", "beef"}} {
				query := fmt.Sprintf(`{"service":"ls_users","query":{%q:%q}}`, selector.field, selector.hash)
				w := completeLookupRequest(h, query, false, "1")
				assertComplete(t, w, n, false)
				if w.Header().Get("X-Overlay-Gasp-Enabled") != "true" || w.Header().Get("X-Overlay-Gasp-Initial-Sync-Done") != "false" {
					t.Fatal(w.Header())
				}
				var answer lookup.LookupAnswer
				if err := json.Unmarshal(w.Body.Bytes(), &answer); err != nil || len(answer.Outputs) != min(n, 10000) {
					t.Fatalf("%s sent %d: %v", selector.field, len(answer.Outputs), err)
				}
				for i, item := range answer.Outputs {
					tx, err := transaction.NewTransactionFromBEEF(item.Beef)
					if err != nil || *tx.TxID() != want[i].Txid {
						t.Fatalf("%s item %d is out of order: %v", selector.field, i, err)
					}
				}
			}
		})
	}
}

const completeHashQuery = `{"service":"ls_users","query":{"presentationHash":"abcd"}}`

func TestCompleteLookupWireLossAndExact(t *testing.T) {
	eng, db := newTestEngine(t)
	op, beef := completeFixtureOutput(t, 1, 1)
	store := &completeFixtureStore{beefs: map[transaction.Outpoint]*transaction.Beef{op: beef}}
	eng.Storage = store
	h := NewHandlers(eng)
	batch := new(leveldb.Batch)
	addCompleteFixture(batch, op, 0)
	if err := db.Write(batch, nil); err != nil {
		t.Fatal(err)
	}
	exact := fmt.Sprintf(`{"service":"ls_users","query":{"outpoint":%q}}`, op.String())
	t.Run("exact output keeps legacy body", func(t *testing.T) {
		for _, binary := range []bool{false, true} {
			legacy := completeLookupRequest(h, exact, binary)
			w := completeLookupRequest(h, exact, binary, "1")
			assertComplete(t, w, 1, false)
			if !bytes.Equal(w.Body.Bytes(), legacy.Body.Bytes()) {
				t.Fatal("exact body changed")
			}
		}

	})
	t.Run("merge failure uses JSON but cannot certify", func(t *testing.T) {
		old := serialiseAggregate
		serialiseAggregate = func(*transaction.Beef) ([]byte, error) { return nil, errors.New("private-merge-detail") }
		t.Cleanup(func() { serialiseAggregate = old })
		for _, level := range []slog.Level{slog.LevelDebug, slog.LevelWarn} {
			var logs bytes.Buffer
			before := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: level})))
			w := completeLookupRequest(h, completeHashQuery, true, "1")
			slog.SetDefault(before)
			assertComplete(t, w, 1, false)
			if w.Header().Get("Content-Type") != "application/json" ||
				!strings.Contains(w.Body.String(), `"beef":[`) ||
				strings.Contains(logs.String(), "private-merge-detail") {
				t.Fatal("fallback body or diagnostics")
			}
		}
	})
	t.Run("binary sizing drops unusable output", func(t *testing.T) {
		old := parseAnswerBEEF
		parseAnswerBEEF = func([]byte) (*transaction.Transaction, error) { return nil, errors.New("private-sizing-detail") }
		t.Cleanup(func() { parseAnswerBEEF = old })
		for _, level := range []slog.Level{slog.LevelDebug, slog.LevelWarn} {
			var logs bytes.Buffer
			before := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: level})))
			w := completeLookupRequest(h, completeHashQuery, true, "1")
			slog.SetDefault(before)
			assertComplete(t, w, 1, false)
			if strings.Contains(logs.String(), "private-sizing-detail") {
				t.Fatal("aggregate diagnostic leaked")
			}
		}
	})
	t.Run("missing hydration and missing vout", func(t *testing.T) {
		delete(store.beefs, op)
		assertComplete(t, completeLookupRequest(h, exact, false, "1"), 1, false)
		bad := op
		bad.Index = 1
		store.beefs[bad] = beef
		batch.Reset()
		addCompleteFixture(batch, bad, 2)
		if err := db.Write(batch, nil); err != nil {
			t.Fatal(err)
		}
		for _, binary := range []bool{false, true} {
			assertComplete(t, completeLookupRequest(h, completeHashQuery, binary, "1"), 2, false)
		}
	})
}

func TestCompleteLookupCapsFinalBytes(t *testing.T) {
	eng, db := newTestEngine(t)
	store := &completeFixtureStore{beefs: make(map[transaction.Outpoint]*transaction.Beef)}
	eng.Storage = store
	batch := new(leveldb.Batch)
	for i := range 3 {
		op, beef := completeFixtureOutput(t, i, 1<<20)
		addCompleteFixture(batch, op, i)
		store.beefs[op] = beef
	}
	if err := db.Write(batch, nil); err != nil {
		t.Fatal(err)
	}
	h := NewHandlers(eng)
	for _, binary := range []bool{false, true} {
		w := completeLookupRequest(h, completeHashQuery, binary, "1")
		assertComplete(t, w, 3, false)
		if int64(w.Body.Len()) > peerhygiene.MaxLookupResponseBytes {
			t.Fatal(w.Body.Len())
		}
	}
}

func TestCompleteLookupCapsNilHydrationAttempts(t *testing.T) {
	eng, db := newTestEngine(t)
	store := &completeFixtureStore{}
	eng.Storage = store
	h := NewHandlers(eng)
	batch := new(leveldb.Batch)
	for i := range 10001 {
		op, _ := completeFixtureOutput(t, i, 1)
		addCompleteFixture(batch, op, i)
	}
	if err := db.Write(batch, nil); err != nil {
		t.Fatal(err)
	}
	w := completeLookupRequest(h, completeHashQuery, false, "1")
	if store.calls != 10000 {
		t.Errorf("%d hydration attempts", store.calls)
	}
	assertComplete(t, w, 10001, false)
}

func TestCompleteLookupIndexRefusals(t *testing.T) {
	eng, db := newTestEngineWithSplitLookup(t)
	h := NewHandlers(eng)
	op, beef := completeFixtureOutput(t, 6, 1)
	eng.Storage = &completeFixtureStore{beefs: map[transaction.Outpoint]*transaction.Beef{op: beef}}
	batch := new(leveldb.Batch)
	addCompleteFixture(batch, op, 1)
	if err := db.Write(batch, nil); err != nil {
		t.Fatal(err)
	}
	assertRefusal := func(t *testing.T, query string) {
		t.Helper()
		w := completeLookupRequest(h, query, false, "1")
		if w.Code != http.StatusServiceUnavailable || w.Body.String() != "{\"status\":\"error\",\"message\":\"lookup could not enumerate all matches\",\"code\":\"lookup_incomplete\"}\n" ||
			w.Header().Get("X-Overlay-Complete") != "" || w.Header().Get("X-Overlay-Total") != "" {
			t.Errorf("HTTP %d %s %v", w.Code, w.Body, w.Header())
		}
	}
	key := []byte(fmt.Sprintf("lk_users:item:%s:0", op.Txid.String()))
	recovery := `{"service":"ls_users","query":{"recoveryHash":"beef"}}`
	exact := fmt.Sprintf(`{"service":"ls_users","query":{"outpoint":%q}}`, op.String())
	for _, fault := range []struct {
		name, row string
		queries   []string
	}{
		{"decode", "{private-record-detail", []string{completeHashQuery, recovery, exact}},
		{"empty record", "{}", []string{completeHashQuery, recovery, exact}},
		{"missing hash", `{"presentation_hash":"abcd","admitted_at":1}`, []string{completeHashQuery, recovery, exact}},
		{"malformed hash", `{"presentation_hash":"abcd","recovery_hash":"not hex","admitted_at":1}`, []string{completeHashQuery, recovery, exact}},
		{"presentation mismatch", `{"presentation_hash":"abcd00","recovery_hash":"beef","admitted_at":1}`, []string{completeHashQuery}},
		{"recovery mismatch", `{"presentation_hash":"abcd","recovery_hash":"beef00","admitted_at":1}`, []string{recovery}},
	} {
		t.Run(fault.name, func(t *testing.T) {
			if err := db.Put(key, []byte(fault.row), nil); err != nil {
				t.Fatal(err)
			}
			for _, query := range fault.queries {
				assertRefusal(t, query)
			}
		})
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	assertRefusal(t, completeHashQuery)
}

func TestOverlayLookupLegacyAggregateFallbackGolden(t *testing.T) {
	eng, db := newTestEngine(t)
	op, beef := completeFixtureOutput(t, 1, 1)
	eng.Storage = &completeFixtureStore{beefs: map[transaction.Outpoint]*transaction.Beef{op: beef}}
	batch := new(leveldb.Batch)
	addCompleteFixture(batch, op, 1)
	if err := db.Write(batch, nil); err != nil {
		t.Fatal(err)
	}
	old := serialiseAggregate
	serialiseAggregate = func(*transaction.Beef) ([]byte, error) { return nil, errors.New("aggregate unavailable") }
	t.Cleanup(func() { serialiseAggregate = old })
	w := completeLookupRequest(NewHandlers(eng), completeHashQuery, true)
	atomic, err := beef.AtomicBytes(&op.Txid)
	if err != nil {
		t.Fatal(err)
	}
	numbers := make([]int, len(atomic))
	for i, b := range atomic {
		numbers[i] = int(b)
	}
	encoded, err := json.Marshal(numbers)
	if err != nil {
		t.Fatal(err)
	}
	want := fmt.Sprintf(`{"type":"output-list","outputs":[{"beef":%s,"outputIndex":0}]}`+"\n", encoded)
	if w.Code != http.StatusOK || w.Header().Get("Content-Type") != "application/json" ||
		w.Header().Get("X-Overlay-Complete") != "" || w.Body.String() != want {
		t.Fatalf("fallback status %d headers %v body %s", w.Code, w.Header(), w.Body)
	}
}
