package txrelay

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

type fixTransport func(*http.Request) (*http.Response, error)

const fixedStatusTxID = "1111111111111111111111111111111111111111111111111111111111111111"

func (f fixTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func fixResponse(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header:     make(http.Header),
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func fixClient(endpoint BroadcasterEndpoint, transport fixTransport) *ARCClient {
	c := NewARCClientFromBroadcasters([]BroadcasterEndpoint{endpoint})
	c.client.Transport = transport
	return c
}

func TestBSV400RefusalRequiresSubmittedTxID(t *testing.T) {
	ef, txid := testEFAndTxID(t)
	tests := []struct {
		name, returned string
		refused        bool
	}{
		{"missing", "", false},
		{"padded", " " + txid + " ", false},
		{"mismatched", strings.Repeat("0", 64), false},
		{"matching uppercase", strings.ToUpper(txid), true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			body := `{"status":465,"txid":"` + tc.returned + `","detail":"fee too low"}`
			c := fixClient(BroadcasterEndpoint{Kind: BroadcasterBSVBroadcaster, URL: "https://bsv.invalid"}, func(*http.Request) (*http.Response, error) {
				return fixResponse(http.StatusBadRequest, body), nil
			})
			_, err := c.Submit(eftCopy(ef))
			var arcErr *ARCHTTPError
			if !errors.As(err, &arcErr) {
				t.Fatalf("error type = %T, want ARCHTTPError", err)
			}
			if got := arcErr.Refused(); got != tc.refused {
				t.Fatalf("Refused = %v, want %v: %v", got, tc.refused, err)
			}
			if !tc.refused && arcErr.StatusCode != http.StatusBadRequest {
				t.Fatalf("unbound body promoted to %d", arcErr.StatusCode)
			}
		})
	}
}

func TestBSV202RejectedIsResolvedBeforeClassification(t *testing.T) {
	ef, txid := testEFAndTxID(t)
	tests := []struct {
		name       string
		lookupCode int
		lookupBody string
		wantStatus string
		wantErr    bool
	}{
		{"real verdict", 200, `{"txid":"` + txid + `","txStatus":"REJECTED","extraInfo":"script validation failed"}`, "REJECTED", false},
		{"no network verdict", 200, `{"txid":"` + txid + `","txStatus":"REJECTED","extraInfo":"no network verdict after retries"}`, "UNKNOWN", false},
		{"parent rejected", 200, `{"txid":"` + txid + `","txStatus":"REJECTED","extraInfo":"parent rejected upstream"}`, "UNKNOWN", false},
		{"failed lookup", 500, "failed", "", true},
		{"malformed lookup", 200, "{", "", true},
		{"missing txid", 200, `{"txStatus":"REJECTED","extraInfo":"bad script"}`, "", true},
		{"mismatched txid", 200, `{"txid":"` + strings.Repeat("0", 64) + `","txStatus":"REJECTED","extraInfo":"bad script"}`, "", true},
		{"missing verdict detail", 200, `{"txid":"` + txid + `","txStatus":"REJECTED"}`, "", true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var gets atomic.Int32
			c := fixClient(BroadcasterEndpoint{Kind: BroadcasterBSVBroadcaster, URL: "https://bsv.invalid"}, func(r *http.Request) (*http.Response, error) {
				if r.Method == http.MethodGet {
					gets.Add(1)
					return fixResponse(tc.lookupCode, tc.lookupBody), nil
				}
				return fixResponse(http.StatusAccepted, `{"txid":"`+txid+`","status":202,"txStatus":"REJECTED"}`), nil
			})
			resp, err := c.Submit(eftCopy(ef))
			if gets.Load() != 1 {
				t.Fatalf("status GETs = %d, want 1", gets.Load())
			}
			if tc.wantErr {
				if err == nil {
					t.Fatalf("ambiguous lookup accepted: %+v", resp)
				}
				var arcErr *ARCHTTPError
				if errors.As(err, &arcErr) && arcErr.Refused() {
					t.Fatalf("ambiguous lookup became refusal: %v", err)
				}
				return
			}
			if err != nil || resp == nil || resp.Status != tc.wantStatus {
				t.Fatalf("response=%+v err=%v, want %s", resp, err, tc.wantStatus)
			}
		})
	}
}

func TestStatusAnswersRequireBoundTxIDAndStatus(t *testing.T) {
	want := strings.Repeat("ab", 32)
	wrong := strings.Repeat("cd", 32)
	tests := []struct {
		name, kind, body string
		wantOK           bool
	}{
		{"ARC matching", BroadcasterARC, `{"txid":"` + want + `","txStatus":"MINED"}`, true},
		{"ARC missing txid", BroadcasterARC, `{"txStatus":"MINED"}`, false},
		{"ARC padded txid", BroadcasterARC, `{"txid":" ` + want + ` ","txStatus":"MINED"}`, false},
		{"ARC uppercase txid", BroadcasterARC, `{"txid":"` + strings.ToUpper(want) + `","txStatus":"MINED"}`, false},
		{"ARC mismatched txid", BroadcasterARC, `{"txid":"` + wrong + `","txStatus":"MINED"}`, false},
		{"ARC missing status", BroadcasterARC, `{"txid":"` + want + `","blockHeight":1}`, false},
		{"BSV matching", BroadcasterBSVBroadcaster, `{"txid":"` + want + `","txStatus":"MINED"}`, true},
		{"BSV uppercase normalized", BroadcasterBSVBroadcaster, `{"txid":"` + strings.ToUpper(want) + `","txStatus":"MINED"}`, true},
		{"BSV missing txid", BroadcasterBSVBroadcaster, `{"txStatus":"MINED"}`, false},
		{"BSV padded txid", BroadcasterBSVBroadcaster, `{"txid":" ` + want + ` ","txStatus":"MINED"}`, false},
		{"BSV mismatched txid", BroadcasterBSVBroadcaster, `{"txid":"` + wrong + `","txStatus":"MINED"}`, false},
		{"BSV missing status", BroadcasterBSVBroadcaster, `{"txid":"` + want + `","blockHeight":1}`, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c := fixClient(BroadcasterEndpoint{Kind: tc.kind, URL: "https://status.invalid"}, func(*http.Request) (*http.Response, error) {
				return fixResponse(http.StatusOK, tc.body), nil
			})
			resp, err := c.QueryStatusContext(context.Background(), want)
			if tc.wantOK && (err != nil || resp == nil) {
				t.Fatalf("bound status rejected: response=%+v err=%v", resp, err)
			}
			if !tc.wantOK && err == nil {
				t.Fatalf("unbound status accepted: %+v", resp)
			}
		})
	}
}

func TestStatusQueryRejectsInvalidTxIDBeforeRequest(t *testing.T) {
	var calls atomic.Int32
	c := fixClient(BroadcasterEndpoint{Kind: BroadcasterARC, URL: "https://status.invalid"}, func(*http.Request) (*http.Response, error) {
		calls.Add(1)
		return fixResponse(http.StatusOK, `{}`), nil
	})
	if resp, err := c.QueryStatus(" padded "); err == nil {
		t.Fatalf("invalid query accepted: %+v", resp)
	}
	if calls.Load() != 0 {
		t.Fatalf("invalid query made %d requests", calls.Load())
	}
}

func TestUnparseableSubmitStopsBeforeEveryKind(t *testing.T) {
	for _, kind := range []string{BroadcasterARC, BroadcasterBSVBroadcaster, BroadcasterWhatsOnChain, BroadcasterBitails, BroadcasterBananaBlocks} {
		t.Run(kind, func(t *testing.T) {
			var calls atomic.Int32
			c := fixClient(BroadcasterEndpoint{Kind: kind, URL: "https://submit.invalid"}, func(*http.Request) (*http.Response, error) {
				calls.Add(1)
				return fixResponse(http.StatusOK, `{}`), nil
			})
			if resp, err := c.Submit([]byte{1}); err == nil {
				t.Fatalf("unparseable bytes accepted: %+v", resp)
			}
			if calls.Load() != 0 {
				t.Fatalf("unparseable bytes made %d requests", calls.Load())
			}
		})
	}
}

func TestConcurrentSubmitAndStatusRemainRaceSafe(t *testing.T) {
	ef, txid := testEFAndTxID(t)
	c := fixClient(BroadcasterEndpoint{Kind: BroadcasterARC, URL: "https://arc.invalid"}, func(r *http.Request) (*http.Response, error) {
		status := "SEEN_ON_NETWORK"
		if r.Method == http.MethodGet {
			status = "MINED"
		}
		return fixResponse(http.StatusOK, `{"txid":"`+txid+`","txStatus":"`+status+`"}`), nil
	})
	var wg sync.WaitGroup
	for range 32 {
		wg.Add(2)
		go func() {
			defer wg.Done()
			if _, err := c.Submit(ef); err != nil {
				t.Errorf("Submit: %v", err)
			}
		}()
		go func() {
			defer wg.Done()
			if _, err := c.QueryStatus(txid); err != nil {
				t.Errorf("QueryStatus: %v", err)
			}
		}()
	}
	wg.Wait()
}

func eftCopy(b []byte) []byte { return append([]byte(nil), b...) }
