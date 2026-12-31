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
	"github.com/BSVanon/Anvil/internal/overlay/legacyshim"
	"github.com/BSVanon/Anvil/internal/overlay/overlaytest"
	"github.com/BSVanon/Anvil/internal/overlay/v3engine"
	"github.com/BSVanon/Anvil/internal/testlog"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	p2pchainhash "github.com/libsv/go-p2p/chaincfg/chainhash"
	"github.com/libsv/go-p2p/wire"
	"github.com/stretchr/testify/require"
)

func logLeakOverlayLookupPath(legacy bool) logLeakPathFixture {
	return func(t *testing.T, srv *Server, s *testlog.Sentinels, variant string) (logLeakPathCase, *int) {
		source := &logLeakLookup{wanted: s.TxID, freeform: true}
		eng := engine.NewEngine(&engine.Config{LookupServices: map[string]engine.LookupService{s.Form: source}})
		route := "/lookup"
		if legacy {
			(&legacyshim.Shim{Engine: eng}).Register(srv.Mux(), srv.CorsWrap)
			route = "/overlay/query"
		} else {
			v3engine.NewHandlers(eng).Register(srv.Mux(), srv.CorsWrap)
		}
		tc := logLeakPathCase{target: route, body: fmt.Sprintf(`{"service":%q,"query":%q}`, s.Form, s.TxID),
			status: 200, calls: 1, wantJSON: `{"type":"freeform","result":{"found":true}}`}
		if variant == "helper error" {
			source.err = errors.New(s.Upstream)
			tc.status, tc.wantJSON = 400, `{"status":"error","message":"lookup failed"}`
			if legacy {
				tc.wantJSON = logLeakErrorJSON("lookup failed")
			}
		}
		return tc, &source.calls
	}
}

const (
	logLeakGASPSince   = 1798654321098
	logLeakGASPIndex   = 197
	logLeakBlockHeight = 211
)

func logLeakGASPNodeTx() *transaction.Transaction {
	tx := overlaytest.FundingTx()
	for range logLeakGASPIndex {
		tx.AddOutput(tx.Outputs[0])
	}
	tx.MerklePath.Path[0][0].Hash = tx.TxID()
	return tx
}

func logLeakARCIngestTx(t *testing.T, srv *Server) *transaction.Transaction {
	t.Helper()
	addServerTestChain(t, srv, logLeakBlockHeight-1)
	tx := overlaytest.FundingTx()
	tx.MerklePath.BlockHeight = logLeakBlockHeight
	prev, err := srv.headerStore.HashAtHeight(logLeakBlockHeight - 1)
	require.NoError(t, err)
	root := p2pchainhash.Hash(*tx.TxID())
	header := wire.NewBlockHeader(1, prev, &root, 0x1d00ffff, 0)
	require.NoError(t, srv.headerStore.AddHeaders(logLeakBlockHeight, []*wire.BlockHeader{header}))
	return tx
}

type logLeakOverlayStorage struct {
	engine.Storage
	t         *testing.T
	wantTopic string
	tx        *transaction.Transaction
	err       error
	calls     int
	index     uint32
}

func (f *logLeakOverlayStorage) FindUTXOsForTopic(_ context.Context, topic string, since float64, limit uint32, _ bool) ([]*engine.Output, error) {
	f.calls++
	require.Equal(f.t, f.wantTopic, topic)
	require.EqualValues(f.t, logLeakGASPSince, since)
	require.EqualValues(f.t, 1, limit)
	return []*engine.Output{{Outpoint: transaction.Outpoint{Txid: *f.tx.TxID()}}}, f.err
}

func (f *logLeakOverlayStorage) FindOutput(_ context.Context, outpoint *transaction.Outpoint, topic *string, _ *bool, _ bool) (*engine.Output, error) {
	f.calls++
	require.Equal(f.t, f.wantTopic, *topic)
	require.Equal(f.t, transaction.Outpoint{Txid: *f.tx.TxID(), Index: f.index}, *outpoint)
	if f.err != nil {
		return nil, f.err
	}
	b, err := transaction.NewBeefFromTransaction(f.tx)
	require.NoError(f.t, err)
	return &engine.Output{Outpoint: *outpoint, Beef: b}, nil
}

func (*logLeakOverlayStorage) LoadAncillaryBeef(context.Context, *engine.Output) error {
	return nil
}

func (f *logLeakOverlayStorage) FindOutputsForTransaction(_ context.Context, txid *chainhash.Hash, _ bool) ([]*engine.Output, error) {
	f.calls++
	require.Equal(f.t, f.tx.TxID(), txid)
	return nil, f.err
}

func logLeakOverlayChainPath(route string) logLeakPathFixture {
	return func(t *testing.T, srv *Server, s *testlog.Sentinels, variant string) (logLeakPathCase, *int) {
		tx := overlaytest.FundingTx()
		f := &logLeakOverlayStorage{t: t, wantTopic: s.Query}
		switch route {
		case "/arc-ingest":
			tx = logLeakARCIngestTx(t, srv)
		case "/requestForeignGASPNode":
			tx, f.index = logLeakGASPNodeTx(), logLeakGASPIndex
		}
		s.TxID, f.tx = tx.TxID().String(), tx
		eng := engine.NewEngine(&engine.Config{Storage: f, ChainTracker: srv.headerStore.(*headers.Store)})
		v3engine.NewHandlers(eng).Register(srv.Mux(), srv.CorsWrap)
		tc := logLeakPathCase{target: route, status: 200, calls: 1, headers: http.Header{"X-Bsv-Topic": {s.Query}}}
		var errorStatus int
		var errorMessage string
		switch route {
		case "/arc-ingest":
			s.RegisterExact("merkle path", tx.MerklePath.Hex())
			s.RegisterExact("funding block height", fmt.Sprint(tx.MerklePath.BlockHeight))
			tc.body = fmt.Sprintf(`{"txid":%q,"merklePath":%q,"blockHeight":%d}`, s.TxID, tx.MerklePath.Hex(), tx.MerklePath.BlockHeight)
			tc.wantJSON = `{"status":"success"}`
			errorStatus, errorMessage = 400, "arc-ingest failed"
		case "/requestSyncResponse":
			const since = logLeakGASPSince
			s.RegisterExact("GASP since", fmt.Sprint(since))
			tc.body = fmt.Sprintf(`{"since":%d,"limit":1,"probe":%q}`, since, s.Body)
			tc.wantJSON = fmt.Sprintf(`{"UTXOList":[{"txid":%q,"outputIndex":0,"score":0}],"since":%d}`, s.TxID, since)
			tc.successValues = map[string]string{"UTXOList.*.txid": s.TxID, "since": fmt.Sprint(since)}
			errorStatus, errorMessage = 500, "sync response failed"
		case "/requestForeignGASPNode":
			index := fmt.Sprint(f.index)
			outpoint := s.TxID + "." + index
			s.RegisterExact("GASP output index", index)
			tc.body = fmt.Sprintf(`{"graphID":%q,"txid":%q,"outputIndex":%d}`, outpoint, s.TxID, f.index)
			tc.wantJSON = fmt.Sprintf(`{"graphID":%q,"rawTx":%q,"outputIndex":%d,"proof":%q}`, outpoint, tx.Hex(), f.index, tx.MerklePath.Hex())
			tc.successValues = map[string]string{"graphID": outpoint, "outputIndex": index}
			errorStatus, errorMessage = 500, "node lookup failed"
		default:
			t.Fatalf("unexpected overlay route %q", route)
		}
		if variant == "helper error" {
			f.err = errors.New(s.Upstream)
			tc.status, tc.check, tc.successValues = errorStatus, nil, nil
			tc.engineFailure = true
			tc.wantJSON = fmt.Sprintf(`{"status":"error","message":%q}`, errorMessage)
		}
		return tc, &f.calls
	}
}

func logLeakLegacySubmit(t *testing.T, checks *logLeakProbeChecks) {
	logLeakCountedSubmit(t, "/overlay/submit", true, checks, "success", "helper error")
}

func logLeakPinnedSubmitCoverage(t *testing.T, checks *logLeakProbeChecks) {
	checks.run(t, "engine branches", func(t *testing.T) { logLeakPinnedSubmitBranches(t, checks) })
	logLeakCountedSubmit(t, "/submit", false, checks, "success")
}

func logLeakCountedSubmit(t *testing.T, path string, legacy bool, checks *logLeakProbeChecks, variants ...string) {
	for _, variant := range variants {
		checks.runStep(t, variant, variant != "success", func(t *testing.T) {
			id := "GT-7/POST " + path + "/" + variant
			s := testlog.For(id)
			capture := testlog.Start(t)
			srv := testServer(t)
			defer srv.Close()
			tracker := srv.headerStore.(*headers.Store)
			overlaytest.SeedFundingBlock(t, tracker)
			lock := script.Script{script.OpTRUE}
			tx := overlaytest.SpendingTx(t, &transaction.TransactionOutput{Satoshis: 900, LockingScript: &lock})
			beef, err := tx.AtomicBEEF(true)
			require.NoError(t, err)
			s.TxID = tx.TxID().String()
			f := &logLeakSubmitFault{private: errors.New(s.Upstream),
				source: &transaction.Outpoint{Txid: *tx.Inputs[0].SourceTXID}}
			if variant == "helper error" {
				f.fail = "admission"
			}
			eng := engine.NewEngine(&engine.Config{Storage: f, ChainTracker: tracker,
				Managers: map[string]engine.TopicManager{s.Query: f}})
			if legacy {
				(&legacyshim.Shim{Engine: eng}).Register(srv.Mux(), srv.CorsWrap)
			} else {
				v3engine.NewHandlers(eng).Register(srv.Mux(), srv.CorsWrap)
			}
			topics, err := json.Marshal([]string{s.Query})
			require.NoError(t, err)
			registerLogLeakBinaryRequest(&s, beef)
			r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, path, bytes.NewReader(beef))
			setLogLeakHeaders(r, s)
			r.Header.Set("Content-Type", "application/octet-stream")
			if legacy {
				r.Header.Set("X-Topics", string(topics))
			} else {
				r.Header.Set("X-Topics", s.Query)
			}
			w := httptest.NewRecorder()
			auditLogLeakRequest(t, r, &s)
			srv.Handler().ServeHTTP(w, r)
			require.Equal(t, "application/json", w.Header().Get("Content-Type"))
			if variant == "helper error" {
				require.Equal(t, []string{"duplicate check", "input lookup", "admission"}, f.calls)
				logLeakPublicError(http.StatusInternalServerError, "submit failed").withHeaders(corsHeaders.header(false)).
					check(t, w.Code, w.Result().Header, w.Body.String(), s)
				checkLogLeak(t, id, logLeakEngineFindings(t, s, capture, w, ""))
				return
			}
			require.Equal(t, http.StatusOK, w.Code)
			require.Equal(t, []string{"duplicate check", "input lookup", "admission", "mark spent", "insert", "update consumed by", "record"}, f.calls)
			// The only request echo is the top-level topic key.
			want := `{%q:{"outputsToAdmit":[0],"coinsToRetain":[0]}}`
			if !legacy {
				want = `{%q:{"outputsToAdmit":[0],"coinsToRetain":[0],"coinsRemoved":[],"ancillaryTxIDs":[]}}`
			}
			requireLogLeakJSONEq(t, fmt.Sprintf(want, s.Query), w.Body.String())
			checks.success(t, w.Result().Header, len(f.calls))
			checkLogLeak(t, id, append(s.InOutput(capture.Finish()), s.InHeaders(w.Result().Header)...))
		})
	}
}
