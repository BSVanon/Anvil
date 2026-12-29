package api

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	declaredlookup "github.com/BSVanon/Anvil/internal/overlay/declared/lookup"
	"github.com/BSVanon/Anvil/internal/overlay/gaspstatus"
	"github.com/BSVanon/Anvil/internal/overlay/legacyshim"
	"github.com/BSVanon/Anvil/internal/overlay/v3engine"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

type completeRouteService struct {
	engine.LookupService
	formulas []lookup.LookupFormula
	err      error
}

func (s completeRouteService) Lookup(context.Context, *lookup.LookupQuestion) (*lookup.LookupAnswer, error) {
	return &lookup.LookupAnswer{Type: lookup.AnswerTypeFormula, Formulas: s.formulas}, s.err
}

func (s completeRouteService) LookupAll(context.Context, *lookup.LookupQuestion) ([]lookup.LookupFormula, int, bool, error) {
	return s.formulas, len(s.formulas), s.err == nil, s.err
}

type completeRouteStorage struct {
	engine.Storage
	beef *transaction.Beef
}

func (s completeRouteStorage) FindOutput(_ context.Context, op *transaction.Outpoint, _ *string, _ *bool, _ bool) (*engine.Output, error) {
	return &engine.Output{Outpoint: *op, Beef: s.beef}, nil
}

func (completeRouteStorage) LoadAncillaryBeef(context.Context, *engine.Output) error { return nil }

func completeRoutes(t *testing.T) (*Server, *legacyshim.Shim, *engine.Engine, *transaction.Outpoint) {
	t.Helper()
	tx := transaction.NewTransaction()
	lock := script.Script{0x51}
	tx.AddOutput(&transaction.TransactionOutput{LockingScript: &lock, Satoshis: 1})
	beef, err := transaction.NewBeefFromTransaction(tx)
	if err != nil {
		t.Fatal(err)
	}
	op := &transaction.Outpoint{Txid: *tx.TxID()}
	eng := engine.NewEngine(&engine.Config{
		Storage: completeRouteStorage{beef: beef},
		LookupServices: map[string]engine.LookupService{
			"ls_users": completeRouteService{formulas: []lookup.LookupFormula{{Outpoint: op}}},
		},
	})
	srv := testServer(t)
	canonical := v3engine.NewHandlers(eng)
	shim := &legacyshim.Shim{Engine: eng, ServiceTopics: legacyshim.BuiltinServiceTopics()}
	readiness := &gaspstatus.LookupReadiness{ServiceTopics: shim.ServiceTopics}
	canonical.TopicSync, shim.TopicSync = readiness, readiness
	canonical.Register(srv.Mux(), srv.CorsWrap)
	shim.Register(srv.Mux(), srv.CorsWrap)
	return srv, shim, eng, op
}

func completeRoutePost(srv *Server, path, body string, headers map[string][]string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	r.Header.Set("Origin", "https://browser.example")
	for name, values := range headers {
		for _, v := range values {
			r.Header.Add(name, v)
		}
	}
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, r)
	return w
}

const completeRouteQuery = `{"service":"ls_users","query":{"presentationHash":"abcd"}}`

func TestCompleteLookupCORSAndReadiness(t *testing.T) {
	srv, _, _, _ := completeRoutes(t)
	for _, path := range []string{"/lookup", "/overlay/query"} {
		w := httptest.NewRecorder()
		srv.Handler().ServeHTTP(w, preflightRequest(http.MethodPost, path, []string{"x-overlay-want-complete", "x-aggregation"}))
		if w.Code != http.StatusNoContent || !headerHasToken(w.Header().Get("Access-Control-Allow-Headers"), "X-Overlay-Want-Complete") {
			t.Fatalf("%s preflight = %d %v", path, w.Code, w.Header())
		}
		w = completeRoutePost(srv, path, completeRouteQuery, map[string][]string{
			"X-Overlay-Want-Complete": {"1"}, "x-aggregation": {"yes"},
		})
		if w.Code != http.StatusOK || w.Header().Get("X-Overlay-Complete") != "false" ||
			w.Header().Get("X-Overlay-Total") != "1" || w.Header().Get(gaspstatus.TopicSyncDoneHeader) != "false" {
			t.Fatalf("%s got %d %v", path, w.Code, w.Header())
		}
		for _, header := range []string{"X-Overlay-Complete", "X-Overlay-Total"} {
			if !headerHasToken(w.Header().Get("Access-Control-Expose-Headers"), header) {
				t.Fatal(w.Header())
			}
		}
		if path == "/lookup" && w.Header().Get("Content-Type") != "application/octet-stream" {
			t.Fatal(w.Header())
		}
	}
}

func TestCompleteLookupCodedRefusalsAndFixedDiagnostics(t *testing.T) {
	srv, _, _, _ := completeRoutes(t)
	const secret = "PRIVATE-REQUEST-MARKER"
	for _, level := range []slog.Level{slog.LevelDebug, slog.LevelWarn} {
		var logs bytes.Buffer
		before := slog.Default()
		slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: level})))
		for _, path := range []string{"/lookup", "/overlay/query"} {
			cases := []struct {
				name, body, code string
				headers          map[string][]string
				status           int
			}{
				{"wrong", completeRouteQuery, "bad_complete", map[string][]string{"X-Overlay-Want-Complete": {secret}}, 400},
				{"duplicate", completeRouteQuery, "bad_complete", map[string][]string{"X-Overlay-Want-Complete": {"1", secret}}, 400},
				{"joined", completeRouteQuery, "bad_complete", map[string][]string{"X-Overlay-Want-Complete": {"1," + secret}}, 400},
				{"empty", completeRouteQuery, "bad_complete", map[string][]string{"X-Overlay-Want-Complete": {""}}, 400},
				{"cursor", completeRouteQuery, "bad_complete", map[string][]string{"X-Overlay-Want-Complete": {"1"}, "X-Overlay-Cursor": {"0"}}, 400},
				{"malformed", `{"service":` + secret, "", map[string][]string{"X-Overlay-Want-Complete": {"1"}}, 400},
				{"unknown", `{"service":"` + secret + `","query":{}}`, "", map[string][]string{"X-Overlay-Want-Complete": {"1"}}, 400},
			}
			for _, tc := range cases {
				w := completeRoutePost(srv, path, tc.body, tc.headers)
				var response struct{ Code string }
				err := json.Unmarshal(w.Body.Bytes(), &response)
				if err != nil || w.Code != tc.status || response.Code != tc.code || strings.Contains(w.Body.String(), secret) ||
					strings.Contains(fmt.Sprint(w.Header()), secret) || w.Header().Get("X-Overlay-Complete") != "" {
					t.Errorf("%s %s = %d %s %v", path, tc.name, w.Code, w.Body, w.Header())
				}
			}
		}
		slog.SetDefault(before)
		if strings.Contains(logs.String(), secret) {
			t.Error("lookup diagnostic disclosed request data")
		}
	}
}

func TestCompleteLookupLegacyConversionAndLateFailure(t *testing.T) {
	srv, shim, eng, op := completeRoutes(t)
	headers := map[string][]string{"X-Overlay-Want-Complete": {"1"}}
	w := completeRoutePost(srv, "/overlay/query", completeRouteQuery, headers)
	legacy := completeRoutePost(srv, "/overlay/query", completeRouteQuery, nil)
	if w.Header().Get("X-Overlay-Complete") != "false" || w.Body.String() != legacy.Body.String() {
		t.Fatalf("shim output = %s %v", w.Body, w.Header())
	}
	bad := *op
	bad.Index++
	eng.RegisterLookupService("ls_users", completeRouteService{formulas: []lookup.LookupFormula{{Outpoint: &bad}}})
	w = completeRoutePost(srv, "/overlay/query", completeRouteQuery, headers)
	if w.Header().Get("X-Overlay-Complete") != "false" || w.Header().Get("X-Overlay-Total") != "1" {
		t.Fatalf("shim counted a missing vout: %s %v", w.Body, w.Header())
	}
	eng.RegisterLookupService("ls_users", completeRouteService{formulas: []lookup.LookupFormula{{Outpoint: op}}})
	shim.Metadata = map[string]func(*transaction.Outpoint) (json.RawMessage, bool, error){
		"ls_users": func(*transaction.Outpoint) (json.RawMessage, bool, error) { return json.RawMessage("{"), true, nil },
	}
	w = completeRoutePost(srv, "/overlay/query", completeRouteQuery, headers)
	if w.Code != http.StatusInternalServerError || w.Header().Get("X-Overlay-Complete") != "" || w.Header().Get("X-Overlay-Total") != "" {
		t.Fatalf("shim published headers before encoding: %s %v", w.Body, w.Header())
	}
}

type freeformCompleteRouteService struct{ engine.LookupService }

func (freeformCompleteRouteService) Lookup(context.Context, *lookup.LookupQuestion) (*lookup.LookupAnswer, error) {
	return &lookup.LookupAnswer{Type: lookup.AnswerTypeFreeform, Result: "sample"}, nil
}

func TestCompleteLookupEnumerationRefusalsAndCanonicalLateFailure(t *testing.T) {
	srv, _, eng, _ := completeRoutes(t)
	headers := map[string][]string{"X-Overlay-Want-Complete": {"1"}}
	const secret = "PRIVATE-SELECTION-DETAIL"
	for _, tc := range []struct {
		err  error
		code string
	}{
		{errors.New(secret), "lookup_incomplete"},
		{&declaredlookup.Error{Code: declaredlookup.CodeQueryTooBroad, Message: secret}, "candidates_over_limit"},
	} {
		eng.RegisterLookupService("ls_users", completeRouteService{err: tc.err})
		for _, path := range []string{"/lookup", "/overlay/query"} {
			w := completeRoutePost(srv, path, completeRouteQuery, headers)
			var body struct{ Code string }
			if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || w.Code != http.StatusServiceUnavailable ||
				body.Code != tc.code || strings.Contains(w.Body.String(), secret) || w.Header().Get("X-Overlay-Complete") != "" {
				t.Fatalf("%s %d %s %v", path, w.Code, w.Body, w.Header())
			}
		}
	}
	eng.RegisterLookupService("ls_users", freeformCompleteRouteService{})
	headers["x-aggregation"] = []string{"yes"}
	w := completeRoutePost(srv, "/lookup", completeRouteQuery, headers)
	if w.Code != http.StatusInternalServerError || w.Header().Get("X-Overlay-Complete") != "" || w.Header().Get("X-Overlay-Total") != "" {
		t.Fatalf("canonical route published headers before encoding: %s %v", w.Body, w.Header())
	}
}

func TestCompleteLookupShimBudgetsConvertedBody(t *testing.T) {
	srv, _, eng, _ := completeRoutes(t)
	parent := transaction.NewTransaction()
	large := script.Script(bytes.Repeat([]byte{0x51}, 7<<20))
	parent.AddOutput(&transaction.TransactionOutput{LockingScript: &large, Satoshis: 1})
	child := transaction.NewTransaction()
	child.AddInputFromTx(parent, 0, nil)
	small := script.Script{0x51}
	child.AddOutput(&transaction.TransactionOutput{LockingScript: &small, Satoshis: 1})
	beef, err := transaction.NewBeefFromTransaction(child)
	if err != nil {
		t.Fatal(err)
	}
	op := &transaction.Outpoint{Txid: *child.TxID()}
	eng.Storage = completeRouteStorage{beef: beef}
	eng.RegisterLookupService("ls_users", completeRouteService{formulas: []lookup.LookupFormula{{Outpoint: op}}})
	headers := map[string][]string{"X-Overlay-Want-Complete": {"1"}}
	w := completeRoutePost(srv, "/lookup", completeRouteQuery, headers)
	if w.Code != http.StatusOK || w.Header().Get("X-Overlay-Complete") != "false" || w.Header().Get("X-Overlay-Total") != "1" {
		t.Fatalf("canonical large ancestry: %d %v", w.Code, w.Header())
	}
	w = completeRoutePost(srv, "/overlay/query", completeRouteQuery, headers)
	if w.Code != http.StatusOK || w.Header().Get("X-Overlay-Complete") != "false" || w.Header().Get("X-Overlay-Total") != "1" ||
		!strings.Contains(w.Body.String(), op.Txid.String()) {
		t.Fatalf("shim incorrectly budgeted intermediate BEEF: %d %s %v", w.Code, w.Body, w.Header())
	}
}

func TestCompleteLookupBinarySharedBEEF(t *testing.T) {
	srv, _, eng, _ := completeRoutes(t)
	tx := transaction.NewTransaction()
	lock := script.Script(bytes.Repeat([]byte{0x51}, 1<<20))
	tx.AddOutput(&transaction.TransactionOutput{LockingScript: &lock, Satoshis: 1})
	small := script.Script{0x51}
	tx.AddOutput(&transaction.TransactionOutput{LockingScript: &small, Satoshis: 1})
	tx.AddOutput(&transaction.TransactionOutput{LockingScript: &small, Satoshis: 1})
	beef, err := transaction.NewBeefFromTransaction(tx)
	if err != nil {
		t.Fatal(err)
	}
	eng.Storage = completeRouteStorage{beef: beef}
	var formulas []lookup.LookupFormula
	for i := range uint32(3) {
		formulas = append(formulas, lookup.LookupFormula{Outpoint: &transaction.Outpoint{Txid: *tx.TxID(), Index: i}})
	}
	eng.RegisterLookupService("ls_users", completeRouteService{formulas: formulas})
	w := completeRoutePost(srv, "/lookup", completeRouteQuery, map[string][]string{
		"X-Overlay-Want-Complete": {"1"}, "x-aggregation": {"yes"},
	})
	if w.Code != http.StatusOK || w.Header().Get("X-Overlay-Complete") != "false" || w.Header().Get("X-Overlay-Total") != "3" ||
		w.Header().Get("Content-Type") != "application/octet-stream" || w.Body.Len() >= 2<<20 {
		t.Fatalf("shared aggregate: %d %v, %d bytes", w.Code, w.Header(), w.Body.Len())
	}
	decoded := completeFallbackOutpoints(t, "binary", w)
	if len(decoded) != len(formulas) {
		t.Fatalf("decoded %d aggregate outputs, want %d", len(decoded), len(formulas))
	}
	for i, formula := range formulas {
		if decoded[i] != formula.Outpoint.String() {
			t.Fatalf("aggregate output %d = %s, want %s", i, decoded[i], formula.Outpoint)
		}
	}
}

func TestCompleteLookupSoleInvalidVout(t *testing.T) {
	srv, _, eng, op := completeRoutes(t)
	bad := *op
	bad.Index++
	eng.RegisterLookupService("ls_users", completeRouteService{formulas: []lookup.LookupFormula{{Outpoint: &bad}}})
	for _, wire := range []struct {
		name, path string
		binary     bool
	}{
		{"json", "/lookup", false},
		{"binary", "/lookup", true},
		{"shim", "/overlay/query", false},
	} {
		t.Run(wire.name, func(t *testing.T) {
			headers := map[string][]string{"X-Overlay-Want-Complete": {"1"}}
			if wire.binary {
				headers["x-aggregation"] = []string{"yes"}
			}
			w := completeRoutePost(srv, wire.path, completeRouteQuery, headers)
			if w.Header().Get("Content-Type") == "application/octet-stream" {
				count, err := binary.ReadUvarint(bytes.NewReader(w.Body.Bytes()))
				if err != nil || count != 0 {
					t.Errorf("binary output count = %d, %v", count, err)
				}
			} else {
				var answer struct{ Outputs []json.RawMessage }
				if err := json.Unmarshal(w.Body.Bytes(), &answer); err != nil || len(answer.Outputs) != 0 {
					t.Errorf("decoded outputs = %d, %v", len(answer.Outputs), err)
				}
			}
			if w.Code != 200 || w.Header().Get("X-Overlay-Complete") != "false" || w.Header().Get("X-Overlay-Total") != "1" {
				t.Fatalf("HTTP %d, headers %v", w.Code, w.Header())
			}
		})
	}
}
