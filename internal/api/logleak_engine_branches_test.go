package api

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/headers"
	"github.com/BSVanon/Anvil/internal/overlay/overlaytest"
	"github.com/BSVanon/Anvil/internal/overlay/v3engine"
	"github.com/BSVanon/Anvil/internal/testlog"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/stretchr/testify/require"
)

type logLeakHistoryFault struct {
	engine.Storage
	fail       string
	private    error
	parent     *transaction.Transaction
	find, load int
}

func (f *logLeakHistoryFault) FindOutput(_ context.Context, outpoint *transaction.Outpoint, _ *string, _ *bool, _ bool) (*engine.Output, error) {
	f.find++
	if f.fail == "find root" {
		return nil, f.private
	}
	if f.find == 1 {
		root := &engine.Output{Outpoint: *outpoint, Beef: transaction.NewBeefV2()}
		switch f.fail {
		case "load root", "serialize":
		case "encode history", "missing child BEEF", "missing source transaction":
			if _, err := root.Beef.MergeTransaction(f.parent); err != nil {
				return nil, err
			}
			root.OutputsConsumed = []*transaction.Outpoint{{Txid: *f.parent.Inputs[0].SourceTXID}}
		default:
			root.OutputsConsumed = []*transaction.Outpoint{outpoint}
		}
		return root, nil
	}
	if f.fail == "missing transaction" || f.fail == "encode history" {
		return nil, nil
	}
	child := &engine.Output{Outpoint: *outpoint, Beef: transaction.NewBeefV2()}
	if f.fail == "missing child BEEF" {
		child.Beef = nil
	}
	if f.fail == "nested history" && f.find == 2 {
		child.OutputsConsumed = []*transaction.Outpoint{outpoint}
	}
	return child, nil
}

func (f *logLeakHistoryFault) LoadAncillaryBeef(context.Context, *engine.Output) error {
	f.load++
	if f.fail == "load root" || f.fail == "load child" && f.load == 2 {
		return f.private
	}
	return nil
}

func TestLogLeakGT10PinnedLookupBranches(t *testing.T) {
	for _, row := range []struct {
		name       string
		find, load int
	}{
		{"find root", 1, 0},
		{"load root", 1, 1},
		{"load child", 2, 2},
		{"missing transaction", 2, 1},
		{"nested history", 3, 3},
		{"serialize", 1, 1},
		{"encode history", 2, 1},
		{"missing child BEEF", 2, 2},
		{"missing source transaction", 2, 2},
	} {
		t.Run(row.name, func(t *testing.T) {
			id := "GT-10/lookup " + row.name
			s := testlog.For(id)
			capture := testlog.Start(t)
			lock := script.Script{script.OpTRUE}
			parent := overlaytest.SpendingTx(t, &transaction.TransactionOutput{Satoshis: 913, LockingScript: &lock})
			parent.Inputs[0].SourceTransaction = nil
			var childOutpoint string
			switch row.name {
			case "encode history", "missing child BEEF", "missing source transaction":
				s.TxID = parent.TxID().String()
				childOutpoint = parent.Inputs[0].SourceTXID.String() + ".0"
			}
			source := &logLeakLookup{wanted: s.TxID}
			store := &logLeakHistoryFault{fail: row.name, private: errors.New(s.Upstream), parent: parent}
			eng := engine.NewEngine(&engine.Config{Storage: store, LookupServices: map[string]engine.LookupService{s.Form: source}})
			mux := http.NewServeMux()
			server := testServer(t)
			defer server.Close()
			v3engine.NewHandlers(eng).Register(mux, server.CorsWrap)
			w := logLeakDirect(t, mux, http.MethodPost, "/lookup", fmt.Sprintf(`{"service":%q,"query":%q}`, s.Form, s.TxID), s)
			require.Equal(t, http.StatusBadRequest, w.Code)
			requireLogLeakJSONEq(t, `{"status":"error","message":"lookup failed"}`, w.Body.String())
			require.Equal(t, 1, source.calls)
			require.Equal(t, row.find, store.find)
			require.Equal(t, row.load, store.load)
			checkLogLeak(t, id, logLeakEngineFindings(t, s, capture, w, childOutpoint))
		})
	}
}

type logLeakSubmitFault struct {
	engine.Storage
	engine.TopicManager
	engine.LookupService
	source  *transaction.Outpoint
	fail    string
	private error
	calls   []string
}

func (f *logLeakSubmitFault) step(name string) error {
	f.calls = append(f.calls, name)
	if f.fail == name {
		return f.private
	}
	return nil
}

func (f *logLeakSubmitFault) DoesAppliedTransactionExist(context.Context, *overlay.AppliedTransaction) (bool, error) {
	return false, f.step("duplicate check")
}

func (f *logLeakSubmitFault) FindOutputs(_ context.Context, inputs []*transaction.Outpoint, topic string, _ *bool, _ bool) ([]*engine.Output, error) {
	if len(inputs) == 1 && *inputs[0] == *f.source {
		return []*engine.Output{{Outpoint: *f.source, Topic: topic}}, f.step("input lookup")
	}
	return nil, errors.New("unexpected fixture input")
}

func (f *logLeakSubmitFault) IdentifyAdmissibleOutputs(context.Context, *transaction.Beef, *chainhash.Hash, []uint32) (overlay.AdmittanceInstructions, error) {
	a := overlay.AdmittanceInstructions{OutputsToAdmit: []uint32{0}}
	if f.fail != "delete" {
		a.CoinsToRetain = []uint32{0}
	}
	return a, f.step("admission")
}

func (f *logLeakSubmitFault) GetDocumentation() string { return "" }

func (f *logLeakSubmitFault) GetMetaData() *overlay.MetaData { return &overlay.MetaData{} }

func (f *logLeakSubmitFault) DeleteOutput(context.Context, *transaction.Outpoint, string) error {
	return f.step("delete")
}

func (f *logLeakSubmitFault) MarkUTXOsAsSpent(context.Context, []*transaction.Outpoint, string, *chainhash.Hash) error {
	return f.step("mark spent")
}

func (f *logLeakSubmitFault) OutputSpent(context.Context, *engine.OutputSpent) error {
	return f.step("notify spent")
}

func (f *logLeakSubmitFault) InsertOutputs(context.Context, string, *chainhash.Hash, []uint32, []*transaction.Outpoint, *transaction.Beef, []*chainhash.Hash) error {
	return f.step("insert")
}

func (f *logLeakSubmitFault) OutputAdmittedByTopic(context.Context, *engine.OutputAdmittedByTopic) error {
	return f.step("notify admission")
}

func (f *logLeakSubmitFault) UpdateConsumedBy(context.Context, *transaction.Outpoint, string, []*transaction.Outpoint) error {
	return f.step("update consumed by")
}

func (f *logLeakSubmitFault) InsertAppliedTransaction(context.Context, *overlay.AppliedTransaction) error {
	return f.step("record")
}

// The v1.3.1 engine's verifyTransaction (engine.go:420) calls go-sdk
// v1.7.10 spv.Verify. The shared verify implementation in spv/verify.go
// returns false with an error from fees, proveMined or verifyUnmined;
// its only nil-error exit returns true. The verdict branch is unreachable.
func logLeakPinnedSubmitBranches(t *testing.T, checks *logLeakProbeChecks) {
	for _, fail := range []string{"verify", "admission", "delete", "notify admission", "update consumed by", "success"} {
		checks.runStep(t, fail, fail != "success", func(t *testing.T) {
			id := "GT-10/submit " + fail
			s := testlog.For(id)
			capture := testlog.Start(t)
			server := testServer(t)
			defer server.Close()
			tracker := server.headerStore.(*headers.Store)
			overlaytest.SeedFundingBlock(t, tracker)
			lock := script.Script{script.OpTRUE}
			tx := overlaytest.SpendingTx(t, &transaction.TransactionOutput{Satoshis: 900, LockingScript: &lock})
			beef, err := tx.AtomicBEEF(true)
			require.NoError(t, err)
			s.TxID = tx.TxID().String()
			if fail == "delete" || fail == "update consumed by" {
				s.TxID = tx.Inputs[0].SourceTXID.String()
			}
			backend := &logLeakSubmitFault{
				fail: fail, private: errors.New(s.Upstream),
				source: &transaction.Outpoint{Txid: *tx.Inputs[0].SourceTXID},
			}
			proof := &logLeakSubmitTracker{Store: tracker}
			if fail == "verify" {
				proof.private = errors.New(s.Upstream)
			}
			eng := engine.NewEngine(&engine.Config{
				Storage: backend, ChainTracker: proof,
				Managers:       map[string]engine.TopicManager{s.Query: backend},
				LookupServices: map[string]engine.LookupService{"ls_fixture": backend},
			})
			mux := http.NewServeMux()
			v3engine.NewHandlers(eng).Register(mux, server.CorsWrap)
			registerLogLeakBinaryRequest(&s, beef)
			req := httptest.NewRequest(http.MethodPost, "/submit", bytes.NewReader(beef))
			setLogLeakHeaders(req, s)
			req.Header.Set("Content-Type", "application/octet-stream")
			req.Header.Set("X-Topics", s.Query)
			w := httptest.NewRecorder()
			auditLogLeakRequest(t, req, &s)
			mux.ServeHTTP(w, req)
			if fail == "success" {
				require.Equal(t, http.StatusOK, w.Code, w.Body.String())
				require.Equal(t, []string{"duplicate check", "input lookup", "admission", "mark spent", "notify spent", "insert", "notify admission", "update consumed by", "record"}, backend.calls)
				requireLogLeakJSONEq(t, fmt.Sprintf(`{%q:{"outputsToAdmit":[0],"coinsToRetain":[0],"coinsRemoved":[],"ancillaryTxIDs":[]}}`, s.Query), w.Body.String())
				// The topic is a contract key. Exact JSON comparison above also
				// rejects additions outside that top-level member.
				found := append(s.InHeaders(w.Result().Header), s.InOutput(capture.Finish())...)
				checkLogLeak(t, id, found)
				checks.success(t, w.Result().Header, len(backend.calls))
				return
			}
			if fail == "verify" {
				require.Equal(t, 2, proof.calls)
				require.Empty(t, backend.calls)
			} else {
				require.NotEmpty(t, backend.calls)
				require.Equal(t, fail, backend.calls[len(backend.calls)-1], w.Body.String())
			}
			logLeakJSONContract(http.StatusBadRequest, `{"status":"error","message":"submit failed"}`).
				withHeaders(corsHeaders.header(false)).check(t, w.Code, w.Result().Header, w.Body.String(), s)
			checkLogLeak(t, id, logLeakEngineFindings(t, s, capture, w, ""))
		})
	}
}

// PreVerify reads the valid proof first. Fail the engine's subsequent
// verification of that same proof so the HTTP route reaches the pinned log.
type logLeakSubmitTracker struct {
	*headers.Store
	private error
	calls   int
}

func (p *logLeakSubmitTracker) IsValidRootForHeight(ctx context.Context, root *chainhash.Hash, height uint32) (bool, error) {
	p.calls++
	if p.calls == 2 && p.private != nil {
		return false, p.private
	}
	return p.Store.IsValidRootForHeight(ctx, root, height)
}

func TestLogLeakGT7PinnedLookupSuccess(t *testing.T) {
	id := "GT-7/lookup success"
	s := testlog.For(id)
	capture := testlog.Start(t)
	source := &logLeakLookup{wanted: s.TxID, freeform: true}
	eng := engine.NewEngine(&engine.Config{LookupServices: map[string]engine.LookupService{s.Form: source}})
	server := testServer(t)
	defer server.Close()
	mux := http.NewServeMux()
	v3engine.NewHandlers(eng).Register(mux, server.CorsWrap)
	w := logLeakDirect(t, mux, http.MethodPost, "/lookup", fmt.Sprintf(`{"service":%q,"query":%q}`, s.Form, s.TxID), s)
	require.Equal(t, 1, source.calls)
	require.Equal(t, http.StatusOK, w.Code)
	requireLogLeakJSONEq(t, "{\"type\":\"freeform\",\"result\":{\"found\":true}}", w.Body.String())
	checkLogLeak(t, id, logLeakAnswerFindings(t, s, capture, w, nil))
}

func TestLogLeakGT10PinnedLookupEntryPoint(t *testing.T) {
	// HTTP uses Anvil's bounded hydration. The dependency's own Lookup
	// entry point is needed for the four error sites it replaces.
	// In v1.3.1 engine.go:829 the parse input is entirely the result of
	// tx.BEEF(). The v1.7.10 writer in transaction/beef.go emits the V1
	// version, BUMPs and topologically ordered transactions; it returns
	// missing ancestry and proof-combination errors before emitting bytes.
	// Anvil's storage parses its BEEF before this rebuild (storage/aux.go,
	// LoadAncillaryBeef). With those parsed inputs the V1 reader consumes
	// the same record layout and indexes. This branch is unreachable for
	// the stored graph used by the route; corrupt in-memory graphs are
	// outside that claim.
	for _, fail := range []string{"find root", "load root", "missing transaction", "serialize"} {
		t.Run(fail, func(t *testing.T) {
			id := "GT-10/engine lookup " + fail
			s := testlog.For(id)
			capture := testlog.Start(t)
			source := &logLeakLookup{wanted: s.TxID}
			store := &logLeakHistoryFault{fail: fail, private: errors.New(s.Upstream)}
			eng := engine.NewEngine(&engine.Config{Storage: store, LookupServices: map[string]engine.LookupService{"ls_fixture": source}})
			answer, err := eng.Lookup(t.Context(), &lookup.LookupQuestion{Service: "ls_fixture", Query: []byte(fmt.Sprintf("%q", s.TxID))})
			require.Error(t, err)
			require.Nil(t, answer)
			require.Equal(t, 1, source.calls)
			require.Positive(t, store.find)
			checkLogLeak(t, id, s.InOutput(capture.Finish()))
		})
	}
}

func logLeakEngineFindings(t *testing.T, s testlog.Sentinels, capture *testlog.Capture, w *httptest.ResponseRecorder, childOutpoint string) []testlog.Finding {
	t.Helper()
	testlog.RequireResponseJSON(t, w.Code, w.Result().Header, w.Body.Bytes())
	out, reply := splitLogLeakEngineOutput(capture.Finish())
	found := logLeakEngineSurfaces(s, out, reply, w)
	if childTxID, _, ok := strings.Cut(childOutpoint, "."); ok {
		child := testlog.Sentinels{TxID: childTxID}
		for _, finding := range logLeakEngineSurfaces(child, out, reply, w) {
			finding.Kind = "child " + finding.Kind
			found = append(found, finding)
		}
	}
	return found
}

func logLeakEngineSurfaces(s testlog.Sentinels, out testlog.Output, reply string, w *httptest.ResponseRecorder) []testlog.Finding {
	found := append(s.InOutput(out), s.Find("log (Anvil reply)", reply)...)
	found = append(found, s.InHeaders(w.Result().Header)...)
	return append(found, s.Find("body", w.Body.String())...)
}

func splitLogLeakEngineOutput(out testlog.Output) (testlog.Output, string) {
	out.Log = out.ExternalLog
	return out, out.AnvilLog
}

func TestLogLeakEngineSourceOwnership(t *testing.T) {
	capture := testlog.Start(t)
	// Both records have the dependency's message. Their caller PCs differ.
	slog.Error("unknown lookup service", "owner", "anvil")
	testlog.DependencyRecord(slog.Default(), slog.String("owner", "dependency"))
	dependency, anvil := splitLogLeakEngineOutput(capture.Finish())
	// The scrubber removes the dependency's attribute before text formatting.
	require.Regexp(t, `^time=\S+ level=ERROR msg="unknown lookup service" owner=anvil\n$`, anvil)
	require.Regexp(t, `^time=\S+ level=ERROR msg="unknown lookup service"\n$`, dependency.Log)
}
