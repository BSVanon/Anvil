package spendwatch_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/api"
	"github.com/BSVanon/Anvil/internal/spendwatch"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

type f4SpentRoute struct{ *spendwatch.Watcher }

func (r f4SpentRoute) CheckDetailed(ctx context.Context, op string) (spendwatch.DetailedResult, error) {
	got, err := r.Watcher.CheckDetailed(ctx, op)
	got.CheckedAt = time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	return got, err
}

type f4Transport func(*http.Request) (*http.Response, error)

func (f f4Transport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestF4NilChainSpentGolden(t *testing.T) {
	source := transaction.NewTransaction()
	source.AddOutput(&transaction.TransactionOutput{Satoshis: 1, LockingScript: &script.Script{script.OpTRUE}})
	txid, spender := source.TxID().String(), strings.Repeat("2", 64)
	w := spendwatch.New(spendwatch.Config{
		WoCBase: "http://provider.invalid",
		HTTPClient: &http.Client{Transport: f4Transport(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(
				`{"txid":"` + spender + `","vin":1,"status":"confirmed"}`))}, nil
		})},
		Source: func(context.Context, string) (*transaction.Transaction, spendwatch.SourceStatus, error) {
			return source, spendwatch.SourceMined, nil
		},
		Verifier: func(context.Context, string, string) (int, error) { return 1, nil },
	})
	handler := api.NewServer(api.ServerConfig{SpentChecker: f4SpentRoute{w}}).Handler()
	for _, cached := range []string{"false", "true"} {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/tx/"+txid+"/0/spent", nil))
		want := `{"txid":"` + txid + `","vout":0,"status":"spent","spent_by":{"txid":"` + spender +
			`","vin":1,"confirmed":true},"checked_at":"2026-11-29T12:00:00Z","cached":` + cached + "}\n"
		if rec.Code != http.StatusOK || rec.Body.String() != want {
			t.Fatalf("code=%d body=%q; want %q", rec.Code, rec.Body.String(), want)
		}
	}
}
