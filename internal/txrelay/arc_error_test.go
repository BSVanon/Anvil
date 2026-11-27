package txrelay

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestARCHTTPErrorRefusedCodes(t *testing.T) {
	refused := map[int]bool{461: true, 462: true, 463: true, 464: true, 465: true, 466: true, 471: true, 472: true, 473: true, 474: true}
	for code := 400; code <= 503; code++ {
		if got := (&ARCHTTPError{StatusCode: code}).Refused(); got != refused[code] {
			t.Fatalf("code %d Refused() = %v, want %v", code, got, refused[code])
		}
	}
}

func TestARCWireContract(t *testing.T) {
	tx := buildSpendableChildTx(t)
	raw := tx.Bytes()
	client := NewARCClient("https://arc.example/base", "secret")
	client.client.Transport = mutationRoundTrip(func(request *http.Request) (*http.Response, error) {
		if request.Header.Get("Authorization") != "Bearer secret" {
			t.Errorf("Authorization = %q", request.Header.Get("Authorization"))
		}
		switch request.Method {
		case http.MethodPost:
			body, _ := io.ReadAll(request.Body)
			if request.URL.Path != "/base/v1/tx" || request.Header.Get("Content-Type") != "application/octet-stream" || !bytes.Equal(body, raw) {
				t.Errorf("POST contract: path=%q content-type=%q body=%x", request.URL.Path, request.Header.Get("Content-Type"), body)
			}
			return mutationResponse(http.StatusCreated, `{"txid":"`+tx.TxID().String()+`","txStatus":"SEEN_ON_NETWORK"}`), nil
		case http.MethodGet:
			if request.URL.Path != "/base/v1/tx/"+tx.TxID().String() {
				t.Errorf("GET path = %q", request.URL.Path)
			}
			return mutationResponse(http.StatusOK, `{"txid":"`+tx.TxID().String()+`","txStatus":"MINED"}`), nil
		default:
			t.Errorf("method = %q", request.Method)
			return mutationResponse(http.StatusMethodNotAllowed, `{}`), nil
		}
	})
	if response, err := client.Submit(raw); err != nil || response.Status != "SEEN_ON_NETWORK" {
		t.Fatalf("Submit = %+v, %v", response, err)
	}
	if response, err := client.QueryStatus(tx.TxID().String()); err != nil || response.Status != "MINED" {
		t.Fatalf("QueryStatus = %+v, %v", response, err)
	}
}

func TestARCSubmitHTTPErrorType(t *testing.T) {
	for _, status := range []int{http.StatusBadRequest, http.StatusInternalServerError} {
		client, raw, _ := mutationClient(t, BroadcasterEndpoint{Kind: BroadcasterARC, URL: "https://arc.example"})
		client.client.Transport = mutationRoundTrip(func(*http.Request) (*http.Response, error) {
			return mutationResponse(status, `{"error":"failed"}`), nil
		})
		_, err := client.Submit(raw)
		var httpErr *ARCHTTPError
		if !errors.As(err, &httpErr) || httpErr.StatusCode != status || httpErr.Body != `{"error":"failed"}` {
			t.Fatalf("status %d error = %v, ARCHTTP=%+v", status, err, httpErr)
		}
	}
}

func TestEndpointSummaryOmitsKeysAndURLDetails(t *testing.T) {
	client := NewARCClientFromBroadcasters([]BroadcasterEndpoint{{
		Kind: BroadcasterARC, URL: "https://user@arc.example:8443/private?token=query-secret", APIKey: "api-secret",
	}})
	summary := client.EndpointSummary()
	if summary != "arc=arc.example:8443" || strings.Contains(summary, "secret") || strings.Contains(summary, "private") || strings.Contains(summary, "user") {
		t.Fatalf("unsafe endpoint summary %q", summary)
	}
}
