package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// CH2-G: a node with channels on lists the method in both discovery documents
// with the terms URL; a node with channels off lists neither, and the markdown
// no longer says channels are absent.
func TestX402DiscoveryListsPaymentChannelsWithTerms(t *testing.T) {
	f := newChannelPaidFixture(t)
	wantTerms := "http://channels.test" + channelTermsPath

	body := discoveryJSON(t, f.srv, "/.well-known/x402")
	if !containsString(body["payment_methods"], channelMethodName) {
		t.Fatalf("payment_methods lacks %q: %v", channelMethodName, body["payment_methods"])
	}
	channel, _ := body["payment_channel"].(map[string]interface{})
	if channel["terms"] != wantTerms || channel["method"] != channelMethodName {
		t.Fatalf("payment_channel = %v, want method %q terms %q", channel, channelMethodName, wantTerms)
	}
	if !containsString(channel["headers"], headerChannelSig) {
		t.Fatalf("payment_channel.headers lacks %q: %v", headerChannelSig, channel["headers"])
	}

	info := discoveryJSON(t, f.srv, "/.well-known/x402-info")
	payment, _ := info["payment"].(map[string]interface{})
	if !containsString(payment["methods"], channelMethodName) {
		t.Fatalf("x402-info payment.methods lacks %q: %v", channelMethodName, payment["methods"])
	}
	infoChannel, _ := payment["channel"].(map[string]interface{})
	if infoChannel["terms"] != wantTerms {
		t.Fatalf("x402-info payment.channel = %v, want terms %q", infoChannel, wantTerms)
	}

	off := testServer(t)
	offBody := discoveryJSON(t, off, "/.well-known/x402")
	if containsString(offBody["payment_methods"], channelMethodName) || offBody["payment_channel"] != nil {
		t.Fatalf("channels off still advertised: %v %v", offBody["payment_methods"], offBody["payment_channel"])
	}
	offInfo := discoveryJSON(t, off, "/.well-known/x402-info")
	offPayment, _ := offInfo["payment"].(map[string]interface{})
	if containsString(offPayment["methods"], channelMethodName) || offPayment["channel"] != nil {
		t.Fatalf("channels off: x402-info still advertises channels: %v", offPayment)
	}

	req := httptest.NewRequest(http.MethodGet, "/.well-known/x402-info", nil)
	req.Header.Set("Accept", "text/markdown")
	w := httptest.NewRecorder()
	off.Handler().ServeHTTP(w, req)
	md := w.Body.String()
	if strings.Contains(md, "No payment channels.") {
		t.Fatal("markdown still says there are no payment channels")
	}
	for _, want := range []string{
		"### Payment Method: Payment Channel (" + channelMethodName + ")",
		channelTermsPath, headerChannelID, headerChannelSeq, headerChannelAmount, headerChannelSig,
		headerChannelAccept, headerChannelBalance, headerChannelError,
	} {
		if !strings.Contains(md, want) {
			t.Errorf("markdown lacks %q", want)
		}
	}
}

func discoveryJSON(t *testing.T, srv *Server, path string) map[string]interface{} {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.Host = "channels.test"
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("GET %s: %d %s", path, w.Code, w.Body.String())
	}
	var body map[string]interface{}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
	return body
}

func containsString(raw interface{}, want string) bool {
	list, _ := raw.([]interface{})
	for _, item := range list {
		if item == want {
			return true
		}
	}
	return false
}
