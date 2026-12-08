package spv

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/BSVanon/Anvil/internal/txsource"
)

func probeHandler(status int, body string, hits *atomic.Int32) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if hits != nil {
			hits.Add(1)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}
}

func probeAnswer(t *testing.T, answers []TxSourceAnswer, source string) TxSourceAnswer {
	t.Helper()
	for _, answer := range answers {
		if answer.Source == source {
			return answer
		}
	}
	t.Fatalf("no %s answer in %+v", source, answers)
	return TxSourceAnswer{}
}

// Each source's answer is reported on its own: a positive not-found, a
// record, or a fault. WhatsOnChain is asked even when ARC answered.
func TestProbeTxSourcesReportsEachSource(t *testing.T) {
	arcRecord := func(status string) string {
		return fmt.Sprintf(`{"txid":%q,"txStatus":%q}`, statusTestTxID, status)
	}
	wocRecord := fmt.Sprintf(`{"txid":%q,"blockheight":900300,"blockhash":"00ab"}`, statusTestTxID)
	cases := []struct {
		name               string
		arcStatus          int
		arcBody            string
		wocStatus          int
		wocBody            string
		arcFound, arcFault bool
		wocFound, wocFault bool
	}{
		{name: "both not found", arcStatus: 404, arcBody: `{}`, wocStatus: 404, wocBody: `Not Found`},
		{name: "ARC fault", arcStatus: 500, arcBody: `{}`, wocStatus: 404, wocBody: ``, arcFault: true},
		{name: "ARC record, WoC not found", arcStatus: 200, arcBody: arcRecord("REJECTED"), wocStatus: 404, arcFound: true},
		{name: "WoC record", arcStatus: 404, arcBody: `{}`, wocStatus: 200, wocBody: wocRecord, wocFound: true},
		{name: "WoC fault", arcStatus: 404, arcBody: `{}`, wocStatus: 503, wocBody: ``, wocFault: true},
		{name: "WoC record of another tx", arcStatus: 404, arcBody: `{}`, wocStatus: 200,
			wocBody: `{"txid":"2222222222222222222222222222222222222222222222222222222222222222","blockheight":1}`, wocFault: true},
		{name: "WoC empty object", arcStatus: 404, arcBody: `{}`, wocStatus: 200, wocBody: `{}`, wocFault: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var wocHits atomic.Int32
			f := fetcherWithARC(t, probeHandler(tc.arcStatus, tc.arcBody, nil), probeHandler(tc.wocStatus, tc.wocBody, &wocHits))
			answers := f.ProbeTxSources(context.Background(), statusTestTxID)
			if len(answers) != 2 || wocHits.Load() != 1 {
				t.Fatalf("answers=%+v after %d WoC request(s), want one answer per source", answers, wocHits.Load())
			}
			arc, woc := probeAnswer(t, answers, BEEFSourceARC), probeAnswer(t, answers, BEEFSourceWoC)
			if arc.Found != tc.arcFound || (arc.Err != nil) != tc.arcFault {
				t.Fatalf("ARC answer %+v, want found=%v fault=%v", arc, tc.arcFound, tc.arcFault)
			}
			if woc.Found != tc.wocFound || (woc.Err != nil) != tc.wocFault {
				t.Fatalf("WoC answer %+v, want found=%v fault=%v", woc, tc.wocFound, tc.wocFault)
			}
		})
	}
}

func TestProbeTxSourcesCarriesStatusAndBlock(t *testing.T) {
	f := fetcherWithARC(t,
		probeHandler(200, fmt.Sprintf(`{"txid":%q,"txStatus":"MINED","blockHeight":900400,"blockHash":"00cd"}`, statusTestTxID), nil),
		probeHandler(200, fmt.Sprintf(`{"txid":%q,"blockheight":0}`, strings.ToUpper(statusTestTxID)), nil),
	)
	answers := f.ProbeTxSources(context.Background(), statusTestTxID)
	arc, woc := probeAnswer(t, answers, BEEFSourceARC), probeAnswer(t, answers, BEEFSourceWoC)
	if !arc.Found || arc.Status != "MINED" || !arc.Mined || arc.BlockHeight != 900400 || !arc.BlockEvidence {
		t.Fatalf("ARC answer %+v, want MINED at 900400 with block evidence", arc)
	}
	if !woc.Found || woc.Mined || woc.BlockEvidence || woc.Status != "SEEN_ON_NETWORK" {
		t.Fatalf("WoC answer %+v, want an unmined record", woc)
	}
}

func TestProbeTxSourcesWithoutARCAsksWoCOnly(t *testing.T) {
	f := wocOnly(t, probeHandler(404, ``, nil))
	answers := f.ProbeTxSources(context.Background(), statusTestTxID)
	if len(answers) != 1 || answers[0].Source != BEEFSourceWoC || answers[0].Found || answers[0].Err != nil {
		t.Fatalf("answers=%+v, want one WoC positive not-found", answers)
	}
}

func TestProbeTxSourcesCancelledIsAFault(t *testing.T) {
	f := fetcherWithARC(t, probeHandler(404, `{}`, nil), probeHandler(404, ``, nil))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for _, answer := range f.ProbeTxSources(ctx, statusTestTxID) {
		if answer.Err == nil {
			t.Fatalf("answer %+v under a cancelled context, want a fault", answer)
		}
	}
}

// FetchBEEFQuiet builds the same BEEF as FetchBEEF without FetchBEEF's
// per-fetch Info line, which names the txid.
func TestFetchBEEFQuietLogsNothing(t *testing.T) {
	const height = uint32(900931)
	fx := newProofFixture(t, 9311, height, 1, 0)
	blockHash := fakeBlockHash(31)
	headers := newTestHeaders().withBlock(t, fx.blk, blockHash)
	btSrv := newProviderStub(t, tscBody(fx.txid, fx.index, "", blockHash, jsonStrings(fx.nodes)), "", 0)

	var logs bytes.Buffer
	f := NewProofFetcher(nil, slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	f.SetBaseURL(wocTxInfo(t, `{}`).URL)
	f.SetTxFolder(writeFolderTx(t, fx.tx))
	f.SetProviders(mustProviders(t, []string{txsource.Bitails}, txsource.URLOverrides{Bitails: btSrv.URL}))
	f.SetHeaderLookup(headers)

	quiet, quietSource, err := f.FetchBEEFQuiet(context.Background(), fx.txid)
	if err != nil {
		t.Fatalf("FetchBEEFQuiet: %v", err)
	}
	requireSPVVerified(t, headers.roots, quiet)
	if strings.Contains(logs.String(), fx.txid) || strings.Contains(logs.String(), "fetched BEEF on demand") {
		t.Fatalf("FetchBEEFQuiet logged the fetch: %s", logs.String())
	}
	loud, loudSource, err := f.FetchBEEF(fx.txid)
	if err != nil || !bytes.Equal(loud, quiet) || loudSource != quietSource {
		t.Fatalf("FetchBEEF = %d bytes from %q, %v; want FetchBEEFQuiet's %d bytes from %q", len(loud), loudSource, err, len(quiet), quietSource)
	}
	if !strings.Contains(logs.String(), "fetched BEEF on demand") {
		t.Fatalf("FetchBEEF no longer logs its fetch: %s", logs.String())
	}
}
