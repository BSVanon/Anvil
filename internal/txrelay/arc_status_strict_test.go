package txrelay

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
)

func strictStatusClient(t *testing.T, answer func(host string) (*http.Response, error), endpoints ...BroadcasterEndpoint) *ARCClient {
	t.Helper()
	client := NewARCClientFromBroadcasters(endpoints)
	client.client.Transport = mutationRoundTrip(func(request *http.Request) (*http.Response, error) {
		return answer(request.URL.Host)
	})
	return client
}

// A strict status query names a positive not-found only when every status
// endpoint answered 404. The ordinary query keeps its error unchanged.
func TestQueryStatusStrictAllNotFound(t *testing.T) {
	client := strictStatusClient(t, func(string) (*http.Response, error) {
		return mutationResponse(http.StatusNotFound, `{"detail":"not found"}`), nil
	},
		BroadcasterEndpoint{Kind: BroadcasterARC, URL: "https://first.example"},
		BroadcasterEndpoint{Kind: BroadcasterBSVBroadcaster, URL: "https://second.example"},
		// A broadcast-only endpoint has no status route and is not counted.
		BroadcasterEndpoint{Kind: BroadcasterWhatsOnChain, URL: "https://third.example"},
	)
	if _, err := client.QueryStatusStrictContext(context.Background(), fixedStatusTxID); !errors.Is(err, ErrStatusNotFound) {
		t.Fatalf("strict status error = %v, want ErrStatusNotFound", err)
	}
	_, err := client.QueryStatusContext(context.Background(), fixedStatusTxID)
	if err == nil || errors.Is(err, ErrStatusNotFound) || !strings.Contains(err.Error(), "first.example: HTTP 404") {
		t.Fatalf("ordinary status error = %v, want the unchanged walk error", err)
	}
}

func TestQueryStatusStrictFaultIsNotNotFound(t *testing.T) {
	transport := errors.New("status transport error")
	cases := []struct {
		name   string
		second func() (*http.Response, error)
	}{
		{"server error", func() (*http.Response, error) { return mutationResponse(http.StatusInternalServerError, `{}`), nil }},
		{"rate limited", func() (*http.Response, error) { return mutationResponse(http.StatusTooManyRequests, `{}`), nil }},
		{"unauthorized", func() (*http.Response, error) { return mutationResponse(http.StatusUnauthorized, `{}`), nil }},
		{"transport", func() (*http.Response, error) { return nil, transport }},
		{"malformed 200", func() (*http.Response, error) { return mutationResponse(http.StatusOK, `{}`), nil }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client := strictStatusClient(t, func(host string) (*http.Response, error) {
				if host == "first.example" {
					return mutationResponse(http.StatusNotFound, `{}`), nil
				}
				return tc.second()
			},
				BroadcasterEndpoint{Kind: BroadcasterARC, URL: "https://first.example"},
				BroadcasterEndpoint{Kind: BroadcasterARC, URL: "https://second.example"},
			)
			response, err := client.QueryStatusStrictContext(context.Background(), fixedStatusTxID)
			if err == nil || response != nil || errors.Is(err, ErrStatusNotFound) {
				t.Fatalf("strict status = %+v, %v, want an ordinary error", response, err)
			}
		})
	}
}

// An endpoint skipped while it cools down was not asked, so the remaining
// 404s are not a positive not-found from every source.
func TestQueryStatusStrictCoolingEndpointIsNotNotFound(t *testing.T) {
	firstDown := true
	client := strictStatusClient(t, func(host string) (*http.Response, error) {
		if host == "first.example" && firstDown {
			return mutationResponse(http.StatusServiceUnavailable, `{}`), nil
		}
		return mutationResponse(http.StatusNotFound, `{}`), nil
	},
		BroadcasterEndpoint{Kind: BroadcasterARC, URL: "https://first.example"},
		BroadcasterEndpoint{Kind: BroadcasterARC, URL: "https://second.example"},
	)
	if _, err := client.QueryStatusStrictContext(context.Background(), fixedStatusTxID); err == nil || errors.Is(err, ErrStatusNotFound) {
		t.Fatalf("first strict status error = %v, want an ordinary error", err)
	}
	firstDown = false // it would answer 404 now, but it is cooling down and is skipped
	if _, err := client.QueryStatusStrictContext(context.Background(), fixedStatusTxID); err == nil || errors.Is(err, ErrStatusNotFound) {
		t.Fatalf("strict status with a cooling endpoint = %v, want an ordinary error", err)
	}
}

func TestQueryStatusStrictCancelledIsNotNotFound(t *testing.T) {
	client := strictStatusClient(t, func(string) (*http.Response, error) {
		return mutationResponse(http.StatusNotFound, `{}`), nil
	}, BroadcasterEndpoint{Kind: BroadcasterARC, URL: "https://first.example"})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := client.QueryStatusStrictContext(ctx, fixedStatusTxID); err == nil || errors.Is(err, ErrStatusNotFound) {
		t.Fatalf("cancelled strict status error = %v, want an ordinary error", err)
	}
}

func TestQueryStatusStrictReturnsFirstAnswer(t *testing.T) {
	body := `{"txid":"` + fixedStatusTxID + `","txStatus":"SEEN_ON_NETWORK"}`
	client := strictStatusClient(t, func(host string) (*http.Response, error) {
		if host == "first.example" {
			return mutationResponse(http.StatusNotFound, `{}`), nil
		}
		return mutationResponse(http.StatusOK, body), nil
	},
		BroadcasterEndpoint{Kind: BroadcasterARC, URL: "https://first.example"},
		BroadcasterEndpoint{Kind: BroadcasterARC, URL: "https://second.example"},
	)
	response, err := client.QueryStatusStrictContext(context.Background(), fixedStatusTxID)
	if err != nil || response == nil || response.Status != "SEEN_ON_NETWORK" {
		t.Fatalf("strict status = %+v, %v, want the 200 answer", response, err)
	}
}
