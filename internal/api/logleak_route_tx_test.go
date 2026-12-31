package api

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/spendwatch"
	"github.com/BSVanon/Anvil/internal/spv"
	"github.com/BSVanon/Anvil/internal/testlog"
	"github.com/stretchr/testify/require"
)

func logLeakTxStatusPath(t *testing.T, srv *Server, s *testlog.Sentinels, variant string) (logLeakPathCase, *int) {
	f := &logLeakFetcher{status: &spv.TxStatusResult{Found: true, Status: "SEEN_ON_NETWORK", Source: "fixture"}, wantID: s.TxID, t: t}
	srv.proofFetcher = f
	tc := logLeakPathCase{target: "/tx/" + s.TxID + "/status", status: 200, calls: 1,
		wantJSON: `{"txid":"` + s.TxID + `","txStatus":"SEEN_ON_NETWORK","currentHeight":0,"confirmations":0,"source":"fixture"}`}
	switch variant {
	case "bad txid":
		tc.target, tc.status, tc.calls = "/tx/"+s.Path+"/status", 400, 0
		tc.wantJSON = logLeakErrorJSON("txid must be 64 hex characters")
	case "not found":
		f.status.Found = false
		tc.status, tc.wantJSON = 404, logLeakErrorJSON("transaction not found")
	case "helper error":
		f.err = errors.New(s.Upstream)
		tc.status, tc.wantJSON = 502, logLeakErrorJSON("tx status lookup unavailable")
	case "unconfigured":
		srv.proofFetcher = nil
		tc.status, tc.calls = 503, 0
		tc.wantJSON = logLeakErrorJSON("tx status unavailable: no proof fetcher configured")
	}
	return tc, &f.statusCalls
}

func logLeakTxBEEFPath(t *testing.T, srv *Server, s *testlog.Sentinels, variant string) (logLeakPathCase, *int) {
	txid, _, proven := makeRefreshBEEFs(t, srv, variant != "validation")
	s.TxID = txid
	f := &logLeakFetcher{beef: proven, wantID: s.TxID, t: t}
	srv.proofFetcher = f
	tc := logLeakPathCase{target: "/tx/" + s.TxID + "/beef", status: 200, calls: 1,
		check: func(t *testing.T, w *httptest.ResponseRecorder) {
			require.NoError(t, checkLogLeakBEEF(w.Body.Bytes(), s.TxID, proven))
			require.Equal(t, "true", w.Result().Header.Get("X-BEEF-Subject-Proven"))
		}}
	switch variant {
	case "bad txid":
		tc.target, tc.status, tc.calls, tc.check = "/tx/"+s.Path+"/beef", 400, 0, nil
		tc.wantJSON = logLeakErrorJSON("txid must be 64 hex characters")
	case "helper error":
		f.err = errors.New(s.Upstream)
		tc.status, tc.check, tc.wantJSON = 404, nil, logLeakErrorJSON("no BEEF available")
	case "subject mismatch":
		tc.target = "/tx/" + testlog.For("different BEEF subject").TxID + "/beef"
		s.TxID = testlog.For("different BEEF subject").TxID
		f.wantID = s.TxID
		tc.status, tc.check, tc.wantJSON = 404, nil, logLeakErrorJSON("fetched proof subject does not match txid")
	case "validation":
		tc.status, tc.check, tc.wantJSON = 404, nil, logLeakErrorJSON("fetched proof failed local header verification")
	case "unconfigured":
		srv.proofFetcher = nil
		tc.status, tc.calls, tc.check = 404, 0, nil
		tc.wantJSON = logLeakErrorJSON("no BEEF envelope found for this txid")
	}
	return tc, &f.beefCalls
}

const logLeakSpentIndex = 193

func logLeakTxSpentPath(t *testing.T, srv *Server, s *testlog.Sentinels, variant string) (logLeakPathCase, *int) {
	index := fmt.Sprint(logLeakSpentIndex)
	s.RegisterExact("spent output index", index)
	calls := 0
	srv.spentChecker = spentCheckerFunc(func(_ context.Context, outpoint string) (spendwatch.DetailedResult, error) {
		calls++
		require.Equal(t, s.TxID+"_"+index, outpoint)
		switch variant {
		case "missing":
			return spendwatch.DetailedResult{}, spendwatch.ErrNoSuchOutput
		case "helper error":
			return spendwatch.DetailedResult{}, errors.New(s.Upstream)
		default:
			return spendwatch.DetailedResult{Status: spendwatch.StatusUnspent, CheckedAt: time.Unix(0, 0).UTC()}, nil
		}
	})
	expected, reason := spendwatch.StatusUnspent, ""
	if variant == "helper error" {
		expected, reason = spendwatch.StatusUnknown, spendwatch.ReasonSourceNotFound
	}
	tc := logLeakPathCase{target: "/tx/" + s.TxID + "/" + index + "/spent", status: 200, calls: 1,
		check: func(t *testing.T, w *httptest.ResponseRecorder) {
			var result spentResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &result))
			require.Equal(t, s.TxID, result.TxID)
			require.Equal(t, uint32(logLeakSpentIndex), result.Vout)
			require.Equal(t, expected, result.Status)
			require.Equal(t, reason, result.Reason)
		}}
	switch variant {
	case "bad txid":
		tc.target, tc.status, tc.calls, tc.check = "/tx/"+s.Path+"/"+index+"/spent", 400, 0, nil
		tc.wantJSON = logLeakErrorJSON("txid must be 64 hex characters")
	case "bad vout":
		tc.target, tc.status, tc.calls, tc.check = "/tx/"+s.TxID+"/"+s.Path+"/spent", 400, 0, nil
		tc.wantJSON = logLeakErrorJSON("vout must be an unsigned 32-bit integer")
	case "missing":
		tc.status, tc.check, tc.wantJSON = 404, nil, logLeakErrorJSON("no such output")
	case "rate":
		srv.spentLimiter = newSpentRouteLimiter(1, false, 1)
		first := logLeakDirect(t, srv.Handler(), http.MethodGet, tc.target, "", *s)
		require.Equal(t, 200, first.Code)
		tc.status = 429
		tc.wantJSON = `{"status":"unknown","reason":"rate_limited"}`
		tc.check = func(t *testing.T, w *httptest.ResponseRecorder) {
			require.Equal(t, "60", w.Result().Header.Get("Retry-After"))
		}
	}
	return tc, &calls
}

func checkLogLeakBEEF(body []byte, txid string, want []byte) error {
	if err := testlog.ValidateJSON(body); err != nil {
		return err
	}
	var fields map[string]string
	if err := json.Unmarshal(body, &fields); err != nil {
		return err
	}
	for key := range fields {
		switch key {
		case "txid", "source", "beef", "confidence":
		default:
			return fmt.Errorf("unknown field %q", key)
		}
	}
	if fields["txid"] != txid || fields["source"] != "fixture" {
		return fmt.Errorf("unexpected BEEF response txid or source: %q, %q", fields["txid"], fields["source"])
	}
	if fields["confidence"] != spv.ConfidenceSPVVerified {
		return fmt.Errorf("unexpected BEEF response confidence: %q", fields["confidence"])
	}
	proof, err := hex.DecodeString(fields["beef"])
	if err != nil {
		return err
	}
	if !bytes.Equal(proof, want) {
		return errors.New("BEEF response differs from the fixture bytes")
	}
	return nil
}
