package txrelay

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestEveryBroadcasterRefusesRedirectsWithCredentials(t *testing.T) {
	ef, txid := testEFAndTxID(t)
	tests := []struct {
		kind, header, value string
	}{
		{BroadcasterARC, "Authorization", "Bearer review-secret"},
		{BroadcasterBSVBroadcaster, "Authorization", "Bearer review-secret"},
		{BroadcasterWhatsOnChain, "Authorization", "review-secret"},
		{BroadcasterBitails, "apikey", "review-secret"},
		{BroadcasterBananaBlocks, "Authorization", "Bearer review-secret"},
	}
	for _, tc := range tests {
		t.Run(tc.kind, func(t *testing.T) {
			var sinkCalls atomic.Int32
			c := fixClient(BroadcasterEndpoint{Kind: tc.kind, URL: "https://source.invalid", APIKey: "review-secret"}, func(r *http.Request) (*http.Response, error) {
				if r.URL.Host == "sink.invalid" {
					sinkCalls.Add(1)
					switch tc.kind {
					case BroadcasterARC:
						return fixResponse(http.StatusOK, `{"txid":"`+txid+`","txStatus":"SEEN_ON_NETWORK"}`), nil
					case BroadcasterBSVBroadcaster:
						return fixResponse(http.StatusAccepted, `{"txid":"`+txid+`","txStatus":"SEEN_ON_NETWORK"}`), nil
					case BroadcasterBitails:
						return fixResponse(http.StatusCreated, `{"txid":"`+txid+`"}`), nil
					default:
						return fixResponse(http.StatusOK, `"`+txid+`"`), nil
					}
				}
				if got := r.Header.Get(tc.header); got != tc.value {
					t.Fatalf("credential header = %q, want %q", got, tc.value)
				}
				resp := fixResponse(http.StatusTemporaryRedirect, "redirect")
				resp.Header.Set("Location", "https://sink.invalid/accepted")
				return resp, nil
			})
			if resp, err := c.Submit(eftCopy(ef)); err == nil {
				t.Fatalf("redirect became provider answer: %+v", resp)
			}
			if sinkCalls.Load() != 0 {
				t.Fatalf("redirect sink received %d requests", sinkCalls.Load())
			}
		})
	}
}

func TestRemoteTextSanitizerBoundsShapesAndRedactsEveryCredential(t *testing.T) {
	ef, _ := testEFAndTxID(t)
	endpoints := []BroadcasterEndpoint{
		{Kind: BroadcasterARC, URL: "https://arc.invalid", APIKey: "primary-secret"},
		{Kind: BroadcasterARC, URL: "https://taal.invalid", APIKey: "legacy-taal-secret"},
	}
	c := NewARCClientFromBroadcasters(endpoints)
	c.client.Transport = fixTransport(func(*http.Request) (*http.Response, error) {
		body := "primary-secret\nlegacy-taal-secret\x00snowman=\xe2\x98\x83 " + strings.Repeat("x", 300)
		return fixResponse(465, body), nil
	})
	_, err := c.Submit(ef)
	var arcErr *ARCHTTPError
	if !errors.As(err, &arcErr) {
		t.Fatalf("error type = %T, want ARCHTTPError", err)
	}
	if strings.Contains(arcErr.Body, "primary-secret") || strings.Contains(arcErr.Body, "legacy-taal-secret") {
		t.Fatalf("sanitized body leaked a credential: %q", arcErr.Body)
	}
	if strings.Count(arcErr.Body, "[redacted]") != 2 {
		t.Fatalf("sanitized body did not redact both credentials: %q", arcErr.Body)
	}
	if len(arcErr.Body) > maxRemoteText {
		t.Fatalf("sanitized body has %d bytes, want <= %d", len(arcErr.Body), maxRemoteText)
	}
	for _, b := range []byte(arcErr.Body) {
		if b < 0x20 || b > 0x7e {
			t.Fatalf("sanitized body contains unsafe byte %#x: %q", b, arcErr.Body)
		}
	}
}

type countedBody struct{ reads atomic.Int32 }

func (b *countedBody) Read([]byte) (int, error) { b.reads.Add(1); return 0, io.EOF }
func (b *countedBody) Close() error             { return nil }

func TestEveryBroadcasterRejectsOversizedBodies(t *testing.T) {
	ef, txid := testEFAndTxID(t)
	kinds := []string{BroadcasterARC, BroadcasterBSVBroadcaster, BroadcasterWhatsOnChain, BroadcasterBitails, BroadcasterBananaBlocks}
	for _, kind := range kinds {
		t.Run(kind+" content length", func(t *testing.T) {
			body := &countedBody{}
			c := fixClient(BroadcasterEndpoint{Kind: kind, URL: "https://size.invalid"}, func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), ContentLength: maxBroadcasterResponse + 1, Body: body}, nil
			})
			if resp, err := c.Submit(eftCopy(ef)); err == nil {
				t.Fatalf("over-limit Content-Length accepted: %+v", resp)
			}
			if body.reads.Load() != 0 {
				t.Fatalf("over-limit Content-Length body was read %d times", body.reads.Load())
			}
		})
		t.Run(kind+" streamed", func(t *testing.T) {
			valid := oversizedValidBody(kind, txid)
			valid += strings.Repeat(" ", maxBroadcasterResponse+1-len(valid))
			c := fixClient(BroadcasterEndpoint{Kind: kind, URL: "https://size.invalid"}, func(*http.Request) (*http.Response, error) {
				resp := fixResponse(successCode(kind), valid)
				resp.ContentLength = -1
				return resp, nil
			})
			if resp, err := c.Submit(eftCopy(ef)); err == nil {
				t.Fatalf("streamed oversized response accepted: %+v", resp)
			}
		})
	}
}

func oversizedValidBody(kind, txid string) string {
	switch kind {
	case BroadcasterARC:
		return `{"txid":"` + txid + `","txStatus":"SEEN_ON_NETWORK"}`
	case BroadcasterBSVBroadcaster:
		return `{"txid":"` + txid + `","txStatus":"SEEN_ON_NETWORK"}`
	case BroadcasterBitails:
		return `{"txid":"` + txid + `"}`
	default:
		return `"` + txid + `"`
	}
}

func successCode(kind string) int {
	if kind == BroadcasterBSVBroadcaster {
		return http.StatusAccepted
	}
	return http.StatusOK
}

func TestAttemptReservesReachEveryLaterDefaultEndpoint(t *testing.T) {
	oldRequest, oldWalk := arcRequestTimeout, broadcasterWalkTimeout
	oldFloor, oldARCReserve, oldSubmitReserve := broadcasterAttemptFloor, broadcasterARCReserve, broadcasterSubmitReserve
	arcRequestTimeout, broadcasterWalkTimeout = 40*time.Millisecond, 120*time.Millisecond
	broadcasterAttemptFloor, broadcasterARCReserve, broadcasterSubmitReserve = 5*time.Millisecond, 20*time.Millisecond, 10*time.Millisecond
	t.Cleanup(func() {
		arcRequestTimeout, broadcasterWalkTimeout = oldRequest, oldWalk
		broadcasterAttemptFloor, broadcasterARCReserve, broadcasterSubmitReserve = oldFloor, oldARCReserve, oldSubmitReserve
	})

	for _, tc := range []struct {
		name    string
		context func() (context.Context, context.CancelFunc)
	}{
		{"walk bound", func() (context.Context, context.CancelFunc) { return context.Background(), func() {} }},
		{"payment-like bound", func() (context.Context, context.CancelFunc) {
			return context.WithTimeout(context.Background(), 40*time.Millisecond)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ef, txid := testEFAndTxID(t)
			var hits [5]atomic.Int32
			endpoints := []BroadcasterEndpoint{
				{Kind: BroadcasterARC, URL: "https://one.invalid"},
				{Kind: BroadcasterBSVBroadcaster, URL: "https://two.invalid"},
				{Kind: BroadcasterWhatsOnChain, URL: "https://three.invalid"},
				{Kind: BroadcasterBitails, URL: "https://four.invalid"},
				{Kind: BroadcasterBananaBlocks, URL: "https://five.invalid"},
			}
			c := NewARCClientFromBroadcasters(endpoints)
			c.client.Transport = fixTransport(func(r *http.Request) (*http.Response, error) {
				index := map[string]int{"one.invalid": 0, "two.invalid": 1, "three.invalid": 2, "four.invalid": 3, "five.invalid": 4}[r.URL.Host]
				hits[index].Add(1)
				if index < 2 {
					<-r.Context().Done()
					return nil, r.Context().Err()
				}
				if index < 4 {
					return fixResponse(http.StatusInternalServerError, "failed"), nil
				}
				return fixResponse(http.StatusOK, `{"txid":"`+txid+`","txStatus":"SEEN_ON_NETWORK","accepted":true}`), nil
			})
			ctx, cancel := tc.context()
			defer cancel()
			resp, err := c.SubmitContext(ctx, ef)
			if err != nil || resp == nil || resp.Status != "SEEN_ON_NETWORK" {
				t.Fatalf("response=%+v err=%v", resp, err)
			}
			for i := range hits {
				if hits[i].Load() != 1 {
					t.Fatalf("endpoint %d hits = %d, want 1", i, hits[i].Load())
				}
			}
		})
	}
}

func TestFirstTimelyAnswerStillEndsTheWalk(t *testing.T) {
	ef, txid := testEFAndTxID(t)
	var calls atomic.Int32
	c := NewARCClientFromBroadcasters([]BroadcasterEndpoint{
		{Kind: BroadcasterARC, URL: "https://first.invalid"},
		{Kind: BroadcasterWhatsOnChain, URL: "https://later.invalid"},
	})
	c.client.Transport = fixTransport(func(r *http.Request) (*http.Response, error) {
		calls.Add(1)
		if r.URL.Host != "first.invalid" {
			t.Fatal("later endpoint was called")
		}
		return fixResponse(http.StatusOK, `{"txid":"`+txid+`","txStatus":"SEEN_ON_NETWORK"}`), nil
	})
	if _, err := c.Submit(ef); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 1 {
		t.Fatalf("calls = %d, want 1", calls.Load())
	}
}

func TestCallerCancellationIsTerminalBetweenAttempts(t *testing.T) {
	ef, _ := testEFAndTxID(t)
	ctx, cancel := context.WithCancel(context.Background())
	var second atomic.Int32
	c := NewARCClientFromBroadcasters([]BroadcasterEndpoint{{Kind: BroadcasterARC, URL: "https://first.invalid"}, {Kind: BroadcasterARC, URL: "https://second.invalid"}})
	c.client.Transport = fixTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "second.invalid" {
			second.Add(1)
		}
		cancel()
		return fixResponse(http.StatusInternalServerError, "failed"), nil
	})
	_, err := c.SubmitContext(ctx, ef)
	if !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "first.invalid: HTTP 500") {
		t.Fatalf("cancellation did not wrap terminal cause and keep summary: %v", err)
	}
	if second.Load() != 0 {
		t.Fatalf("second endpoint called %d times", second.Load())
	}
}

func TestCallerCancellationIsTerminalDuringResponse(t *testing.T) {
	ef, _ := testEFAndTxID(t)
	ctx, cancel := context.WithCancel(context.Background())
	started := make(chan struct{})
	c := fixClient(BroadcasterEndpoint{Kind: BroadcasterARC, URL: "https://arc.invalid"}, func(r *http.Request) (*http.Response, error) {
		close(started)
		<-r.Context().Done()
		return nil, r.Context().Err()
	})
	done := make(chan error, 1)
	go func() { _, err := c.SubmitContext(ctx, ef); done <- err }()
	<-started
	cancel()
	err := <-done
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("response-time cancellation did not remain terminal: %v", err)
	}
}

func TestQueryStatusContextCancelsResponse(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	started := make(chan struct{})
	c := fixClient(BroadcasterEndpoint{Kind: BroadcasterARC, URL: "https://arc.invalid"}, func(r *http.Request) (*http.Response, error) {
		close(started)
		<-r.Context().Done()
		return nil, r.Context().Err()
	})
	done := make(chan error, 1)
	go func() { _, err := c.QueryStatusContext(ctx, fixedStatusTxID); done <- err }()
	<-started
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("status cancellation did not remain terminal: %v", err)
	}
}
