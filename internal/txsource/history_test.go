package txsource

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestConfirmedHistoryUsesDocumentedPagingAndSharedCredentials(t *testing.T) {
	requests := 0
	token := strings.Repeat("ab", 226)
	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		requests++
		if req.Header.Get("Authorization") != "paid-key" {
			t.Fatalf("authorization=%q", req.Header.Get("Authorization"))
		}
		body := ""
		switch requests {
		case 1:
			if req.URL.Path != "/v1/bsv/main/chain/info" {
				t.Fatalf("tip path=%s", req.URL.Path)
			}
			body = `{"blocks":987654}`
		case 2:
			if req.URL.Path != "/v1/bsv/main/address/1abc/confirmed/history" || req.URL.Query().Get("order") != "desc" || req.URL.Query().Get("limit") != "2" || req.URL.Query().Get("token") != "" {
				t.Fatalf("first history URL=%s", req.URL.String())
			}
			body = fmt.Sprintf(`{"result":[{"tx_hash":"%s","height":976492},{"tx_hash":"%s","height":977935}],"nextPageToken":"%s","error":""}`, strings.Repeat("A", 64), strings.Repeat("B", 64), token)
		case 3:
			if req.URL.Query().Get("token") != token || req.URL.Query().Get("order") != "desc" {
				t.Fatalf("next history URL=%s", req.URL.String())
			}
			body = fmt.Sprintf(`{"result":[{"tx_hash":"%s","height":972073},{"tx_hash":"%s","height":974195}],"error":""}`, strings.Repeat("C", 64), strings.Repeat("D", 64))
		default:
			t.Fatalf("unexpected request %d", requests)
		}
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Date": {"Tue, 01 Dec 2026 12:00:00 GMT"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	client := newClient(endpoints[WhatsOnChain], "https://index.example/v1/bsv/main", "paid-key", newBurstGate(10000, 10, 0, time.Minute, time.Hour), &http.Client{Transport: transport})
	providers := &Providers{woc: client}
	first, err := providers.ConfirmedHistory(t.Context(), "1abc", "", 2)
	if err != nil || first.Tip != 987654 || first.NextCursor != token || len(first.Entries) != 2 || first.Entries[0].Height != 976492 || first.Entries[1].Height != 977935 || first.ServerDate.IsZero() {
		t.Fatalf("first=%+v err=%v", first, err)
	}
	second, err := providers.ConfirmedHistory(t.Context(), "1abc", first.NextCursor, 2)
	if err != nil || second.Tip != 0 || len(second.Entries) != 2 || second.Entries[0].Height != 972073 || second.Entries[1].Height != 974195 || requests != 3 {
		t.Fatalf("second=%+v requests=%d err=%v", second, requests, err)
	}
}

func TestConfirmedHistoryFirstPageNotFoundIsEmptyOnly(t *testing.T) {
	for _, cursor := range []string{"", "later-page"} {
		t.Run(fmt.Sprintf("cursor_%q", cursor), func(t *testing.T) {
			transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if cursor == "" && strings.HasSuffix(req.URL.Path, "/chain/info") {
					return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"blocks":987654}`))}, nil
				}
				return &http.Response{StatusCode: http.StatusNotFound, Header: http.Header{"Content-Type": {"text/plain"}}, Body: io.NopCloser(strings.NewReader("Not Found"))}, nil
			})
			client := newClient(endpoints[WhatsOnChain], "https://index.example/v1/bsv/main", "", newBurstGate(10000, 10, 0, time.Minute, time.Hour), &http.Client{Transport: transport})
			page, err := (&Providers{woc: client}).ConfirmedHistory(t.Context(), "1abc", cursor, 2)
			if cursor == "" {
				if err != nil || len(page.Entries) != 0 || page.Tip != 987654 {
					t.Fatalf("first page=%+v err=%v", page, err)
				}
			} else if !errors.Is(err, errProviderNotFound) {
				t.Fatalf("later page error=%v, want not found", err)
			}
		})
	}
}

func TestConfirmedHistoryBoundsAndHTTPSRedirects(t *testing.T) {
	client := newClient(endpoints[WhatsOnChain], "https://index.example/v1/bsv/main", "", newBurstGate(10000, 10, 0, time.Minute, time.Hour), &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"blocks":1}`))}, nil
	})})
	providers := &Providers{woc: client}
	if _, err := providers.ConfirmedHistory(t.Context(), "1abc", "", MaxConfirmedHistoryPage+1); err == nil {
		t.Fatal("accepted an oversized page")
	}

	redirect := providerHTTPClient().CheckRedirect
	request := func(raw string) *http.Request {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		return &http.Request{URL: u}
	}
	via := []*http.Request{request("https://index.example/start")}
	if err := redirect(request("https://index.example/next"), via); err != nil {
		t.Fatalf("same-host HTTPS redirect refused: %v", err)
	}
	if err := redirect(request("http://index.example/next"), via); err == nil {
		t.Fatal("HTTPS downgrade redirect accepted")
	}
	if err := redirect(request("https://other.example/next"), via); err == nil {
		t.Fatal("cross-host redirect accepted")
	}
	tenVia := make([]*http.Request, 10)
	for index := range tenVia {
		tenVia[index] = request("https://index.example/next")
	}
	if err := redirect(request("https://index.example/next"), tenVia); err == nil {
		t.Fatal("ten-hop redirect cap was not enforced")
	}
}
