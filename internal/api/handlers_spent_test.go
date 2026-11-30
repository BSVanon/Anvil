package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/spendwatch"
)

const spentTestTxID = "1100000000000000000000000000000000000000000000000000000000000000"

type spentCheckerFunc func(context.Context, string) (spendwatch.DetailedResult, error)

func (f spentCheckerFunc) CheckDetailed(ctx context.Context, outpoint string) (spendwatch.DetailedResult, error) {
	return f(ctx, outpoint)
}

func spentRequest(t *testing.T, srv *Server, method, path string, ctx context.Context) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(method, path, nil)
	if ctx != nil {
		req = req.WithContext(ctx)
	}
	req.RemoteAddr = "192.0.2.1:1234"
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)
	var body map[string]any
	if w.Body.Len() != 0 {
		_ = json.Unmarshal(w.Body.Bytes(), &body)
	}
	return w, body
}

func TestSpentHandlerResponseShapes(t *testing.T) {
	checked := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		name   string
		result spendwatch.DetailedResult
		check  func(*testing.T, map[string]any)
	}{
		{name: "spent", result: spendwatch.DetailedResult{Status: spendwatch.StatusSpent, SpentBy: &spendwatch.SpentBy{TxID: strings.Repeat("2", 64), Vin: 1, Confirmed: true}, CheckedAt: checked}, check: func(t *testing.T, body map[string]any) {
			spentBy := body["spent_by"].(map[string]any)
			if spentBy["vin"] != float64(1) || spentBy["confirmed"] != true || body["source"] != nil || body["reason"] != nil {
				t.Fatalf("body = %#v", body)
			}
		}},
		{name: "unspent", result: spendwatch.DetailedResult{Status: spendwatch.StatusUnspent, Source: spendwatch.SourceMempool, ProvidersAgreeing: 2, CheckedAt: checked, Cached: true}, check: func(t *testing.T, body map[string]any) {
			if body["source"] != "mempool" || body["providers_agreeing"] != float64(2) || body["cached"] != true || body["spent_by"] != nil {
				t.Fatalf("body = %#v", body)
			}
		}},
		{name: "unknown", result: spendwatch.DetailedResult{Status: spendwatch.StatusUnknown, Reason: spendwatch.ReasonNotEnoughProviders, CheckedAt: checked}, check: func(t *testing.T, body map[string]any) {
			if body["reason"] != spendwatch.ReasonNotEnoughProviders || body["source"] != nil || body["providers_agreeing"] != nil {
				t.Fatalf("body = %#v", body)
			}
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := NewServer(ServerConfig{SpentRatePerMin: 1000, SpentChecker: spentCheckerFunc(func(context.Context, string) (spendwatch.DetailedResult, error) {
				return tt.result, nil
			})})
			w, body := spentRequest(t, srv, http.MethodGet, "/tx/"+spentTestTxID+"/0/spent", nil)
			if w.Code != http.StatusOK || body["txid"] != spentTestTxID || body["vout"] != float64(0) || body["status"] != tt.result.Status || body["checked_at"] == "" {
				t.Fatalf("code=%d body=%#v", w.Code, body)
			}
			tt.check(t, body)
		})
	}
}

func TestSpentHandlerInputNotFoundAndPrivateErrors(t *testing.T) {
	t.Run("bad txid", func(t *testing.T) {
		srv := NewServer(ServerConfig{})
		w, _ := spentRequest(t, srv, http.MethodGet, "/tx/nope/0/spent", nil)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("status = %d", w.Code)
		}
	})
	t.Run("bad vout", func(t *testing.T) {
		srv := NewServer(ServerConfig{})
		w, _ := spentRequest(t, srv, http.MethodGet, "/tx/"+spentTestTxID+"/-1/spent", nil)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("status = %d", w.Code)
		}
	})
	t.Run("no such output", func(t *testing.T) {
		srv := NewServer(ServerConfig{SpentChecker: spentCheckerFunc(func(context.Context, string) (spendwatch.DetailedResult, error) {
			return spendwatch.DetailedResult{}, spendwatch.ErrNoSuchOutput
		})})
		w, body := spentRequest(t, srv, http.MethodGet, "/tx/"+spentTestTxID+"/2/spent", nil)
		if w.Code != http.StatusNotFound || body["error"] != "no such output" {
			t.Fatalf("code=%d body=%#v", w.Code, body)
		}
	})
	t.Run("raw error hidden", func(t *testing.T) {
		srv := NewServer(ServerConfig{SpentChecker: spentCheckerFunc(func(context.Context, string) (spendwatch.DetailedResult, error) {
			return spendwatch.DetailedResult{}, errors.New("private upstream detail")
		})})
		w, body := spentRequest(t, srv, http.MethodGet, "/tx/"+spentTestTxID+"/0/spent", nil)
		if w.Code != http.StatusOK || body["reason"] != spendwatch.ReasonSourceNotFound || strings.Contains(w.Body.String(), "private upstream") {
			t.Fatalf("code=%d body=%s", w.Code, w.Body.String())
		}
	})
}

func TestSpentHandlerDeadlineRateLimitAndCORS(t *testing.T) {
	t.Run("handler deadline", func(t *testing.T) {
		checkerErr := make(chan error, 1)
		srv := NewServer(ServerConfig{SpentChecker: spentCheckerFunc(func(ctx context.Context, _ string) (spendwatch.DetailedResult, error) {
			<-ctx.Done()
			checkerErr <- ctx.Err()
			return spendwatch.DetailedResult{Status: spendwatch.StatusUnknown, Reason: spendwatch.ReasonTimeout, CheckedAt: time.Now().UTC()}, nil
		})})
		srv.spentTimeout = 25 * time.Millisecond
		start := time.Now()
		w, body := spentRequest(t, srv, http.MethodGet, "/tx/"+spentTestTxID+"/0/spent", context.Background())
		elapsed := time.Since(start)
		if w.Code != http.StatusOK || body["reason"] != spendwatch.ReasonTimeout || !errors.Is(<-checkerErr, context.DeadlineExceeded) || elapsed > 500*time.Millisecond {
			t.Fatalf("code=%d body=%#v elapsed=%v", w.Code, body, time.Since(start))
		}
	})
	t.Run("per IP rate limit", func(t *testing.T) {
		srv := NewServer(ServerConfig{SpentRatePerMin: 1, SpentChecker: spentCheckerFunc(func(context.Context, string) (spendwatch.DetailedResult, error) {
			return spendwatch.DetailedResult{Status: spendwatch.StatusUnknown, Reason: spendwatch.ReasonNotEnoughProviders, CheckedAt: time.Now().UTC()}, nil
		})})
		first, _ := spentRequest(t, srv, http.MethodGet, "/tx/"+spentTestTxID+"/0/spent", nil)
		second, body := spentRequest(t, srv, http.MethodGet, "/tx/"+spentTestTxID+"/0/spent", nil)
		if first.Code != http.StatusOK || second.Code != http.StatusTooManyRequests || second.Header().Get("Retry-After") == "" || body["reason"] != spendwatch.ReasonRateLimited {
			t.Fatalf("first=%d second=%d retry=%q body=%#v", first.Code, second.Code, second.Header().Get("Retry-After"), body)
		}
	})
	t.Run("preflight", func(t *testing.T) {
		srv := NewServer(ServerConfig{})
		req := httptest.NewRequest(http.MethodOptions, "/tx/"+spentTestTxID+"/0/spent", nil)
		req.Header.Set("Origin", "https://client.invalid")
		req.Header.Set("Access-Control-Request-Method", http.MethodGet)
		w := httptest.NewRecorder()
		srv.Handler().ServeHTTP(w, req)
		if w.Code != http.StatusNoContent || w.Header().Get("Access-Control-Allow-Origin") != "*" || !strings.Contains(w.Header().Get("Access-Control-Allow-Methods"), "GET") {
			t.Fatalf("code=%d headers=%v", w.Code, w.Header())
		}
	})
}
