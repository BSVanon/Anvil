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

type mutationRoundTrip func(*http.Request) (*http.Response, error)

func (fn mutationRoundTrip) RoundTrip(request *http.Request) (*http.Response, error) {
	return fn(request)
}

func mutationResponse(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header:     make(http.Header),
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func mutationClient(t *testing.T, endpoints ...BroadcasterEndpoint) (*ARCClient, []byte, string) {
	t.Helper()
	tx := buildSpendableChildTx(t)
	return NewARCClientFromBroadcasters(endpoints), tx.Bytes(), tx.TxID().String()
}

func TestMutationGuardTransportFailureContinuesWalk(t *testing.T) {
	client, raw, txid := mutationClient(t,
		BroadcasterEndpoint{Kind: BroadcasterARC, URL: "https://first.example"},
		BroadcasterEndpoint{Kind: BroadcasterARC, URL: "https://second.example"},
	)
	client.client.Transport = mutationRoundTrip(func(request *http.Request) (*http.Response, error) {
		if request.URL.Host == "first.example" {
			return nil, errors.New("network down")
		}
		return mutationResponse(http.StatusOK, `{"txid":"`+txid+`","txStatus":"SEEN_ON_NETWORK"}`), nil
	})
	response, err := client.Submit(raw)
	if err != nil || response == nil || response.Status != "SEEN_ON_NETWORK" {
		t.Fatalf("Submit = %+v, %v", response, err)
	}
}

func TestMutationGuardARCRefusalStopsWalk(t *testing.T) {
	client, raw, txid := mutationClient(t,
		BroadcasterEndpoint{Kind: BroadcasterARC, URL: "https://first.example"},
		BroadcasterEndpoint{Kind: BroadcasterARC, URL: "https://second.example"},
	)
	var secondHits atomic.Int32
	client.client.Transport = mutationRoundTrip(func(request *http.Request) (*http.Response, error) {
		if request.URL.Host == "first.example" {
			return mutationResponse(465, `{"title":"fee too low"}`), nil
		}
		secondHits.Add(1)
		return mutationResponse(http.StatusOK, `{"txid":"`+txid+`","txStatus":"SEEN_ON_NETWORK"}`), nil
	})
	_, err := client.Submit(raw)
	var httpErr *ARCHTTPError
	if !errors.As(err, &httpErr) || httpErr.StatusCode != 465 || secondHits.Load() != 0 {
		t.Fatalf("Submit error=%v HTTP=%+v second hits=%d", err, httpErr, secondHits.Load())
	}
}

func TestMutationGuardSubmitOnlyErrorIsAmbiguous(t *testing.T) {
	client, raw, _ := mutationClient(t, BroadcasterEndpoint{Kind: BroadcasterWhatsOnChain, URL: "https://woc.example"})
	client.client.Transport = mutationRoundTrip(func(*http.Request) (*http.Response, error) {
		return mutationResponse(http.StatusBadRequest, `"unexpected response code 500: Missing inputs"`), nil
	})
	_, err := client.Submit(raw)
	var httpErr *ARCHTTPError
	if err == nil || errors.As(err, &httpErr) {
		t.Fatalf("Submit error=%v unexpectedly exposes ARCHTTP=%+v", err, httpErr)
	}
}

func TestMutationGuardCooldownSkipsFailedEndpoint(t *testing.T) {
	client, raw, txid := mutationClient(t,
		BroadcasterEndpoint{Kind: BroadcasterARC, URL: "https://first.example"},
		BroadcasterEndpoint{Kind: BroadcasterARC, URL: "https://second.example"},
	)
	var firstHits atomic.Int32
	client.client.Transport = mutationRoundTrip(func(request *http.Request) (*http.Response, error) {
		if request.URL.Host == "first.example" {
			firstHits.Add(1)
			return mutationResponse(http.StatusServiceUnavailable, `{}`), nil
		}
		return mutationResponse(http.StatusOK, `{"txid":"`+txid+`","txStatus":"SEEN_ON_NETWORK"}`), nil
	})
	for i := 0; i < 2; i++ {
		if _, err := client.Submit(raw); err != nil {
			t.Fatal(err)
		}
	}
	if firstHits.Load() != 1 {
		t.Fatalf("cooling endpoint received %d requests, want 1", firstHits.Load())
	}
}

func TestMutationGuardMapsSeenMultipleNodes(t *testing.T) {
	if got := mapBSVStatus("SEEN_MULTIPLE_NODES", ""); got != "SEEN_ON_NETWORK" {
		t.Fatalf("mapped status = %q, want SEEN_ON_NETWORK", got)
	}
}

func TestBSVBroadcasterStatusMapping(t *testing.T) {
	tests := []struct{ status, extra, want string }{
		{"SEEN_MULTIPLE_NODES", "", "SEEN_ON_NETWORK"},
		{"IMMUTABLE", "", "MINED"},
		{"REJECTED", "no network verdict from peers", "UNKNOWN"},
		{"REJECTED", "parent rejected: abc", "UNKNOWN"},
		{"REJECTED", "script failed", "REJECTED"},
		{"QUEUED", "", "QUEUED"},
	}
	for _, test := range tests {
		if got := mapBSVStatus(test.status, test.extra); got != test.want {
			t.Fatalf("mapBSVStatus(%q, %q) = %q, want %q", test.status, test.extra, got, test.want)
		}
	}
}

func TestMutationGuardBitails201ErrorIsNotSuccess(t *testing.T) {
	body := []byte(`{"txid":"abc","error":{"code":-25,"message":"missing-inputs"}}`)
	if txid, ok := parseTxIDServiceSuccess(BroadcasterBitails, http.StatusCreated, body); ok {
		t.Fatalf("Bitails error counted as success with txid %q", txid)
	}
}

func TestStatusQueriesShareSubmitCooldown(t *testing.T) {
	client, raw, txid := mutationClient(t,
		BroadcasterEndpoint{Kind: BroadcasterBSVBroadcaster, URL: "https://first.example"},
		BroadcasterEndpoint{Kind: BroadcasterARC, URL: "https://second.example"},
	)
	var firstStatusHits atomic.Int32
	client.client.Transport = mutationRoundTrip(func(request *http.Request) (*http.Response, error) {
		if request.URL.Host == "first.example" {
			if request.Method == http.MethodGet {
				firstStatusHits.Add(1)
			}
			return mutationResponse(http.StatusServiceUnavailable, `{}`), nil
		}
		return mutationResponse(http.StatusOK, `{"txid":"`+txid+`","txStatus":"SEEN_ON_NETWORK"}`), nil
	})
	if _, err := client.Submit(raw); err != nil {
		t.Fatal(err)
	}
	if _, err := client.QueryStatus(txid); err != nil {
		t.Fatal(err)
	}
	if firstStatusHits.Load() != 0 {
		t.Fatalf("status query did not share submit cooldown: first endpoint got %d GETs", firstStatusHits.Load())
	}
}

func TestBSVBroadcasterHungPollHonorsWindow(t *testing.T) {
	oldInterval, oldWindow := bsvPollInterval, bsvPollWindow
	bsvPollInterval, bsvPollWindow = time.Millisecond, 20*time.Millisecond
	t.Cleanup(func() { bsvPollInterval, bsvPollWindow = oldInterval, oldWindow })
	client, raw, txid := mutationClient(t, BroadcasterEndpoint{Kind: BroadcasterBSVBroadcaster, URL: "https://bsv.example"})
	client.client.Transport = mutationRoundTrip(func(request *http.Request) (*http.Response, error) {
		if request.Method == http.MethodPost {
			return mutationResponse(http.StatusAccepted, `{"txid":"`+txid+`","status":202,"txStatus":"RECEIVED"}`), nil
		}
		<-request.Context().Done()
		return nil, request.Context().Err()
	})
	started := time.Now()
	response, err := client.SubmitContext(context.Background(), raw)
	if err != nil || response == nil || response.Status != "RECEIVED" {
		t.Fatalf("Submit = %+v, %v", response, err)
	}
	if elapsed := time.Since(started); elapsed > 200*time.Millisecond {
		t.Fatalf("hung poll outlived its %v window: %v", bsvPollWindow, elapsed)
	}
}

func TestQueryStatusAllFailedWrapsLastError(t *testing.T) {
	client := NewARCClientFromBroadcasters([]BroadcasterEndpoint{
		{Kind: BroadcasterARC, URL: "https://first.example"},
		{Kind: BroadcasterBSVBroadcaster, URL: "https://last.example"},
	})
	lastErr := errors.New("last status transport error")
	client.client.Transport = mutationRoundTrip(func(request *http.Request) (*http.Response, error) {
		if request.URL.Host == "first.example" {
			return mutationResponse(http.StatusNotFound, `{}`), nil
		}
		return nil, lastErr
	})
	_, err := client.QueryStatus(fixedStatusTxID)
	if !errors.Is(err, lastErr) || !strings.Contains(err.Error(), "first.example: HTTP 404") {
		t.Fatalf("QueryStatus error = %v, want earlier summary and wrapped last error", err)
	}
}
