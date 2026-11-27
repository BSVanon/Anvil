package spv

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/txsource"
)

// wocTxInfo is a WhatsOnChain whose tx-info endpoint answers every request
// with 200 and body.
func wocTxInfo(t *testing.T, body string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// TestFetchBEEF_WoCTxInfoUnconfirmedOnlyForThisTxid: WhatsOnChain's tx-info
// reply counts as a definitive "unconfirmed", which asks no provider for a
// proof, only when it is WhatsOnChain's record of the requested txid with no
// confirmed height. Any other reply ({}, null, an error object, another
// tx's record, a height out of range) is an error, and the provider list is
// still asked.
func TestFetchBEEF_WoCTxInfoUnconfirmedOnlyForThisTxid(t *testing.T) {
	const height = uint32(900930)
	fx := newProofFixture(t, 9301, height, 1, 0)
	other := newProofFixture(t, 9302, height, 1, 0)
	blockHash := fakeBlockHash(30)
	headers := newTestHeaders().withBlock(t, fx.blk, blockHash)
	proof := tscBody(fx.txid, fx.index, "", blockHash, jsonStrings(fx.nodes))

	for _, tc := range []struct {
		name            string
		body            string
		wantUnconfirmed bool
	}{
		{"empty object", `{}`, false},
		{"null", `null`, false},
		{"error object", `{"error":"rate limited"}`, false},
		{"another tx's record", fmt.Sprintf(`{"txid":%q,"blockheight":0}`, other.txid), false},
		{"height out of range", fmt.Sprintf(`{"txid":%q,"blockheight":5000000000}`, fx.txid), false},
		{"this tx, height 0", fmt.Sprintf(`{"txid":%q,"blockheight":0}`, fx.txid), true},
		{"this tx, no height field", fmt.Sprintf(`{"txid":%q}`, strings.ToUpper(fx.txid)), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			btSrv := newProviderStub(t, proof, "", 0)
			f := NewProofFetcher(nil, slog.Default())
			f.SetBaseURL(wocTxInfo(t, tc.body).URL)
			f.SetTxFolder(writeFolderTx(t, fx.tx))
			f.SetProviders(mustProviders(t, []string{txsource.Bitails}, txsource.URLOverrides{Bitails: btSrv.URL}))
			f.SetHeaderLookup(headers)

			beef, source, err := f.FetchBEEF(fx.txid)
			if tc.wantUnconfirmed {
				if err == nil || !strings.Contains(err.Error(), "unconfirmed") {
					t.Fatalf("FetchBEEF error = %v, want a definitive unconfirmed", err)
				}
				if n := btSrv.proofHits.Load(); n != 0 {
					t.Fatalf("Bitails proof requests = %d after a definitive unconfirmed, want 0", n)
				}
				return
			}
			if err != nil {
				t.Fatalf("FetchBEEF: %v (the provider list must still be asked)", err)
			}
			if source != txsource.Bitails || btSrv.proofHits.Load() != 1 {
				t.Fatalf("source %q after %d Bitails proof request(s), want bitails after 1", source, btSrv.proofHits.Load())
			}
			requireSPVVerified(t, headers.roots, beef)
		})
	}
}

// TestFetchBlockHeight_WoCTxInfoParse pins fetchBlockHeight's reading of a
// WhatsOnChain tx-info reply on its own.
func TestFetchBlockHeight_WoCTxInfoParse(t *testing.T) {
	txid := strings.Repeat("ab", 32)
	for _, tc := range []struct {
		body    string
		want    uint32
		wantErr bool
	}{
		{fmt.Sprintf(`{"txid":%q,"blockheight":977000}`, txid), 977000, false},
		{`{"blockheight":977000}`, 977000, false}, // a height is only a candidate; it is checked against the headers
		{fmt.Sprintf(`{"txid":%q,"blockheight":0}`, txid), 0, false},
		{fmt.Sprintf(`{"txid":%q,"blockheight":-1}`, txid), 0, false},
		{`{}`, 0, true},
		{`null`, 0, true},
		{`{"error":"rate limited"}`, 0, true},
		{fmt.Sprintf(`{"txid":%q,"blockheight":0}`, strings.Repeat("cd", 32)), 0, true},
		{fmt.Sprintf(`{"txid":%q,"blockheight":5000000000}`, txid), 0, true},
		{`not json`, 0, true},
	} {
		f := NewProofFetcher(nil, slog.Default())
		f.SetBaseURL(wocTxInfo(t, tc.body).URL)
		got, err := f.fetchBlockHeight(context.Background(), txid)
		if tc.wantErr != (err != nil) || got != tc.want {
			t.Fatalf("body %s: got (%d, %v), want (%d, error %v)", tc.body, got, err, tc.want, tc.wantErr)
		}
	}
}
