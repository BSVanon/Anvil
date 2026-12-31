package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/BSVanon/Anvil/internal/headers"
	"github.com/BSVanon/Anvil/internal/overlay/overlaytest"
	"github.com/BSVanon/Anvil/internal/overlay/v3engine"
	"github.com/BSVanon/Anvil/internal/testlog"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/stretchr/testify/require"
)

type logLeakLookup struct {
	engine.LookupService
	wanted   string
	err      error
	freeform bool
	calls    int
}

func (l *logLeakLookup) Lookup(_ context.Context, q *lookup.LookupQuestion) (*lookup.LookupAnswer, error) {
	l.calls++
	var txid string
	if err := json.Unmarshal(q.Query, &txid); err != nil {
		return nil, err
	}
	if txid != l.wanted {
		return nil, errors.New("wrong fixture query")
	}
	if l.err != nil {
		return nil, l.err
	}
	if l.freeform {
		return &lookup.LookupAnswer{Type: lookup.AnswerTypeFreeform, Result: map[string]bool{"found": true}}, nil
	}
	hash, err := chainhash.NewHashFromHex(txid)
	if err != nil {
		return nil, err
	}
	return &lookup.LookupAnswer{Type: lookup.AnswerTypeFormula, Formulas: []lookup.LookupFormula{{Outpoint: &transaction.Outpoint{Txid: *hash}, History: func(*transaction.Beef, uint32, uint32) bool { return true }}}}, nil
}

type logLeakEngineStorage struct {
	engine.Storage
	calls int
}

func (s *logLeakEngineStorage) FindOutput(_ context.Context, outpoint *transaction.Outpoint, _ *string, _ *bool, _ bool) (*engine.Output, error) {
	s.calls++
	if s.calls == 1 {
		return &engine.Output{Outpoint: *outpoint, Beef: transaction.NewBeefV2(),
			OutputsConsumed: []*transaction.Outpoint{{Txid: outpoint.Txid}}}, nil
	}
	return nil, errors.New("fixture history read failed")
}

func (s *logLeakEngineStorage) LoadAncillaryBeef(context.Context, *engine.Output) error { return nil }

func (s *logLeakEngineStorage) DoesAppliedTransactionExist(context.Context, *overlay.AppliedTransaction) (bool, error) {
	s.calls++
	return false, errors.New("fixture submission read failed")
}

type logLeakTopic struct{ engine.TopicManager }

func (logLeakTopic) GetMetaData() *overlay.MetaData { return &overlay.MetaData{} }

func TestLogLeakGT10GR1PinnedEngine(t *testing.T) {
	t.Run("lookup history", logLeakEngineLookup)
	t.Run("submit", logLeakEngineSubmit)
}

func logLeakEngineLookup(t *testing.T) {
	s := testlog.For("GT-10/lookup")
	capture := testlog.Start(t)
	source := &logLeakLookup{wanted: s.TxID}
	store := &logLeakEngineStorage{}
	eng := engine.NewEngine(&engine.Config{Storage: store, LookupServices: map[string]engine.LookupService{s.Form: source}})
	mux := http.NewServeMux()
	server := testServer(t)
	v3engine.NewHandlers(eng).Register(mux, server.CorsWrap)
	body := fmt.Sprintf(`{"service":%q,"query":%q}`, s.Form, s.TxID)
	w := logLeakDirect(t, mux, http.MethodPost, "/lookup", body, s)
	require.GreaterOrEqual(t, w.Code, 400)
	require.Equal(t, 1, source.calls)
	require.Equal(t, 2, store.calls)
	found := append(s.InOutput(capture.Finish()), s.InHeaders(w.Result().Header)...)
	checkLogLeak(t, "GT-10/lookup", append(found, s.Find("body", w.Body.String())...))
}

func logLeakEngineSubmit(t *testing.T) {
	s := testlog.For("GT-10/submit")
	capture := testlog.Start(t)
	server := testServer(t)
	tracker := server.headerStore.(*headers.Store)
	overlaytest.SeedFundingBlock(t, tracker)
	tx := overlaytest.FundingTx()
	s.TxID = tx.TxID().String()
	beef, err := tx.AtomicBEEF(true)
	require.NoError(t, err)
	store := &logLeakEngineStorage{}
	eng := engine.NewEngine(&engine.Config{Storage: store, ChainTracker: tracker,
		Managers: map[string]engine.TopicManager{s.Query: logLeakTopic{}}})
	mux := http.NewServeMux()
	v3engine.NewHandlers(eng).Register(mux, server.CorsWrap)
	registerLogLeakBinaryRequest(&s, beef)
	r := httptest.NewRequest(http.MethodPost, "/submit", bytes.NewReader(beef))
	r.Header.Set("Content-Type", "application/octet-stream")
	r.Header.Set("X-Topics", s.Query)
	w := httptest.NewRecorder()
	auditLogLeakRequest(t, r, &s)
	mux.ServeHTTP(w, r)
	testlog.RequireResponseJSON(t, w.Code, w.Result().Header, w.Body.Bytes())
	require.GreaterOrEqual(t, w.Code, 400)
	require.Equal(t, 1, store.calls, w.Body.String())
	found := append(s.InOutput(capture.Finish()), s.InHeaders(w.Result().Header)...)
	checkLogLeak(t, "GT-10/submit", append(found, s.Find("body", w.Body.String())...))
}
