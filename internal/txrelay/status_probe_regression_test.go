package txrelay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func TestTxIDLessDuplicatesNeedBoundProbe(t *testing.T) {
	ef, _ := testEFAndTxID(t)
	tests := []struct {
		name, kind, body string
		status           int
	}{
		{"WhatsOnChain 257", BroadcasterWhatsOnChain, `{"code":257}`, http.StatusBadRequest},
		{"Bitails minus 27", BroadcasterBitails, `{"error":{"code":-27,"message":"already known"}}`, http.StatusCreated},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			client := fixClient(BroadcasterEndpoint{Kind: test.kind, URL: "https://duplicate.invalid"}, func(*http.Request) (*http.Response, error) {
				return fixResponse(test.status, test.body), nil
			})
			var infoCalls atomic.Int32
			client.SetStatusInfoFetcher(func(context.Context, string) ([]byte, error) {
				infoCalls.Add(1)
				return nil, errors.New("status unavailable")
			})

			response, err := client.SubmitContextWithOptions(context.Background(), ef, SubmitOptions{ResolveDuplicates: true})
			if err == nil || response != nil {
				t.Fatalf("resolved duplicate = %+v, %v; want unresolved", response, err)
			}
			if infoCalls.Load() != 1 {
				t.Fatalf("status info calls = %d, want 1", infoCalls.Load())
			}

			response, err = client.Submit(eftCopy(ef))
			if response != nil || !IsDuplicateSubmit(response, err) {
				t.Fatalf("payment-style submit = %+v, %v; want duplicate refusal", response, err)
			}
		})
	}
}

func TestExactRejectedProbeFinalizesDoubleSpend(t *testing.T) {
	ef, txid := testEFAndTxID(t)
	client := fixClient(BroadcasterEndpoint{Kind: BroadcasterARC, URL: "https://arc.invalid"}, func(request *http.Request) (*http.Response, error) {
		status := "DOUBLE_SPEND_ATTEMPTED"
		if request.Method == http.MethodGet {
			status = "REJECTED"
		}
		body, _ := json.Marshal(ARCResponse{TxID: txid, Status: status})
		return fixResponse(http.StatusOK, string(body)), nil
	})

	response, err := client.SubmitContextWithOptions(context.Background(), ef, SubmitOptions{ResolveDuplicates: true})
	if err != nil || response == nil || response.TxID != txid || response.Status != "REJECTED" || response.AlreadyKnown {
		t.Fatalf("final verdict = %+v, %v", response, err)
	}
}

func TestExactRejectedProbeFinalizesQueued(t *testing.T) {
	ef, txid := testEFAndTxID(t)
	client := fixClient(BroadcasterEndpoint{Kind: BroadcasterARC, URL: "https://arc.invalid"}, func(request *http.Request) (*http.Response, error) {
		status := "QUEUED"
		if request.Method == http.MethodGet {
			status = "REJECTED"
		}
		body, _ := json.Marshal(ARCResponse{TxID: txid, Status: status})
		return fixResponse(http.StatusOK, string(body)), nil
	})

	response, err := client.SubmitContextWithOptions(context.Background(), ef, SubmitOptions{ResolveDuplicates: true})
	if err != nil || response == nil || response.Status != "REJECTED" || response.TxID != txid {
		t.Fatalf("final verdict = %+v, %v", response, err)
	}
}

func TestHeldQueuedIsReplacedByExactRejectedProbe(t *testing.T) {
	ef, txid := testEFAndTxID(t)
	client := NewARCClientFromBroadcasters([]BroadcasterEndpoint{
		{Kind: BroadcasterBananaBlocks, URL: "https://banana.invalid"},
		{Kind: BroadcasterWhatsOnChain, URL: "https://woc.invalid"},
		{Kind: BroadcasterARC, URL: "https://arc.invalid"},
	})
	client.client.Transport = fixTransport(func(request *http.Request) (*http.Response, error) {
		switch request.URL.Host {
		case "banana.invalid":
			return fixResponse(http.StatusOK, `{"txid":"`+txid+`","txStatus":"QUEUED","accepted":true}`), nil
		case "woc.invalid":
			return fixResponse(http.StatusBadRequest, `{"code":257}`), nil
		default:
			body, _ := json.Marshal(ARCResponse{TxID: txid, Status: "REJECTED"})
			return fixResponse(http.StatusOK, string(body)), nil
		}
	})

	response, err := client.SubmitContextWithOptions(context.Background(), ef, SubmitOptions{ResolveDuplicates: true})
	if err != nil || response == nil || response.Status != "REJECTED" || response.TxID != txid {
		t.Fatalf("held answer verdict = %+v, %v", response, err)
	}
}

func TestWalkKeepsStrongestBoundLifecycleAnswer(t *testing.T) {
	ef, txid := testEFAndTxID(t)
	client := NewARCClientFromBroadcasters([]BroadcasterEndpoint{
		{Kind: BroadcasterBananaBlocks, URL: "https://strong.invalid"},
		{Kind: BroadcasterBananaBlocks, URL: "https://weak.invalid"},
	})
	client.client.Transport = fixTransport(func(request *http.Request) (*http.Response, error) {
		status := "ACCEPTED_BY_NETWORK"
		if request.URL.Host == "weak.invalid" {
			status = "QUEUED"
		}
		return fixResponse(http.StatusOK, `{"txid":"`+txid+`","txStatus":"`+status+`","accepted":true}`), nil
	})

	response, err := client.Submit(ef)
	if err != nil || response == nil || response.Status != "ACCEPTED_BY_NETWORK" || response.TxID != txid {
		t.Fatalf("ranked answer = %+v, %v", response, err)
	}
}

func TestWalkRanksConfirmedAndPreservesUnknownStatuses(t *testing.T) {
	ef, txid := testEFAndTxID(t)
	tests := []struct {
		name, first, second, want string
	}{
		{"confirmed then queued", "CONFIRMED", "QUEUED", "CONFIRMED"},
		{"queued then confirmed", "QUEUED", "CONFIRMED", "CONFIRMED"},
		{"unknown then queued", "FUTURE_ARC_STATUS", "QUEUED", "FUTURE_ARC_STATUS"},
		{"queued then unknown", "QUEUED", "FUTURE_ARC_STATUS", "QUEUED"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			client := NewARCClientFromBroadcasters([]BroadcasterEndpoint{
				{Kind: BroadcasterBananaBlocks, URL: "https://first.invalid"},
				{Kind: BroadcasterBananaBlocks, URL: "https://second.invalid"},
			})
			client.client.Transport = fixTransport(func(request *http.Request) (*http.Response, error) {
				status := test.first
				if request.URL.Host == "second.invalid" {
					status = test.second
				}
				return fixResponse(http.StatusOK, `{"txid":"`+txid+`","txStatus":"`+status+`","accepted":true}`), nil
			})

			response, err := client.Submit(eftCopy(ef))
			if err != nil || response == nil || response.Status != test.want || response.TxID != txid {
				t.Fatalf("ranked answer = %+v, %v; want %s", response, err, test.want)
			}
		})
	}
}

func TestExactRejectedPreservesHeldConfirmedAndUnknownStatuses(t *testing.T) {
	for _, status := range []string{"CONFIRMED", "FUTURE_ARC_STATUS"} {
		t.Run(status, func(t *testing.T) {
			held := &ARCResponse{TxID: fixedStatusTxID, Status: status}
			probe := &ARCResponse{TxID: fixedStatusTxID, Status: "REJECTED"}
			if got := resolvedBroadcastResponse(held, probe); got != nil {
				t.Fatalf("held %s answer was replaced by %+v", status, got)
			}
		})
	}
}

func TestExactRejectedDoesNotReplaceHeldNetworkAnswer(t *testing.T) {
	held := &ARCResponse{TxID: fixedStatusTxID, Status: "SEEN_ON_NETWORK"}
	probe := &ARCResponse{TxID: fixedStatusTxID, Status: "REJECTED"}
	if got := resolvedBroadcastResponse(held, probe); got != nil {
		t.Fatalf("network-held answer was replaced by %+v", got)
	}
	if laterARCStatus("STORED", "STORED") {
		t.Fatal("a lifecycle tie replaced the first bound answer")
	}
}

func TestDuplicateClassificationExcludesAmbiguousCompetingSpends(t *testing.T) {
	if IsDuplicateSubmit(&ARCResponse{Status: "DOUBLE_SPEND_ATTEMPTED"}, nil) {
		t.Fatal("DOUBLE_SPEND_ATTEMPTED was classified as a duplicate")
	}
	missing := &ARCHTTPError{StatusCode: 462, Body: "inputs missing or spent"}
	if IsDuplicateSubmit(nil, missing) || !IsMissingInputsSubmit(missing) {
		t.Fatal("ARC 462 did not remain separately ambiguous")
	}
	if !IsDuplicateSubmit(&ARCResponse{AlreadyKnown: true}, nil) {
		t.Fatal("an already-known result was not classified as a duplicate")
	}
}

func TestConcurrentResubmissionsShareOneProbe(t *testing.T) {
	ef, txid := testEFAndTxID(t)
	var gets atomic.Int32
	client := fixClient(BroadcasterEndpoint{Kind: BroadcasterARC, URL: "https://arc.invalid"}, func(request *http.Request) (*http.Response, error) {
		if request.Method == http.MethodPost {
			return fixResponse(462, "duplicate"), nil
		}
		gets.Add(1)
		body, _ := json.Marshal(ARCResponse{TxID: txid, Status: "SEEN_ON_NETWORK"})
		return fixResponse(http.StatusOK, string(body)), nil
	})

	const requests = 24
	var wg sync.WaitGroup
	errs := make(chan error, requests)
	for range requests {
		wg.Add(1)
		go func() {
			defer wg.Done()
			response, err := client.SubmitContextWithOptions(context.Background(), eftCopy(ef), SubmitOptions{ResolveDuplicates: true})
			if err != nil || response == nil || response.TxID != txid || response.Status != "SEEN_ON_NETWORK" {
				errs <- fmt.Errorf("response=%+v err=%v", response, err)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	if gets.Load() != 1 {
		t.Fatalf("status probe fan-out = %d, want 1", gets.Load())
	}
}

func TestStatusProbeNodeWideBoundAndCooldown(t *testing.T) {
	var active, maximum atomic.Int32
	var saturatedOnce sync.Once
	saturated := make(chan struct{})
	release := make(chan struct{})
	handler := func(request *http.Request) (*http.Response, error) {
		current := active.Add(1)
		for {
			old := maximum.Load()
			if current <= old || maximum.CompareAndSwap(old, current) {
				break
			}
		}
		if current == maxConcurrentStatusProbe {
			saturatedOnce.Do(func() { close(saturated) })
		}
		<-release
		active.Add(-1)
		txid := strings.TrimPrefix(request.URL.Path, "/v1/tx/")
		body, _ := json.Marshal(ARCResponse{TxID: txid, Status: "SEEN_ON_NETWORK"})
		return fixResponse(http.StatusOK, string(body)), nil
	}
	clients := []*ARCClient{
		fixClient(BroadcasterEndpoint{Kind: BroadcasterARC, URL: "https://arc-one.invalid"}, handler),
		fixClient(BroadcasterEndpoint{Kind: BroadcasterARC, URL: "https://arc-two.invalid"}, handler),
	}

	const probes = maxConcurrentStatusProbe * 3
	var wg sync.WaitGroup
	for i := range probes {
		wg.Add(1)
		go func(client *ARCClient) {
			defer wg.Done()
			client.ProbeStatusContext(context.Background(), fmt.Sprintf("%064x", i+1))
		}(clients[i%len(clients)])
	}
	<-saturated
	close(release)
	wg.Wait()
	if got := maximum.Load(); got != maxConcurrentStatusProbe {
		t.Fatalf("maximum concurrent probes = %d, want %d", got, maxConcurrentStatusProbe)
	}

	var calls atomic.Int32
	cooling := fixClient(BroadcasterEndpoint{Kind: BroadcasterARC, URL: "https://cooldown.invalid"}, func(*http.Request) (*http.Response, error) {
		calls.Add(1)
		return fixResponse(http.StatusInternalServerError, "unavailable"), nil
	})
	cooling.ProbeStatusContext(context.Background(), fmt.Sprintf("%064x", 1))
	cooling.ProbeStatusContext(context.Background(), fmt.Sprintf("%064x", 2))
	if calls.Load() != 1 {
		t.Fatalf("cooling endpoint was probed %d times, want 1", calls.Load())
	}
}
