package v3engine

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestDeclaredSubmitRefusalMappings(t *testing.T) {
	for _, test := range []struct {
		err        error
		status     int
		code       string
		retryAfter string
	}{
		{ErrDeclaredStorageFull, http.StatusInsufficientStorage, "topic_storage_full", ""},
		{ErrTopicMultipleMatches, http.StatusUnprocessableEntity, "topic_multiple_matches", ""},
		{ErrTopicTxBEEFTooLarge, http.StatusUnprocessableEntity, "topic_tx_beef_too_large", ""},
		{ErrNetworkRejected, http.StatusUnprocessableEntity, "network_rejected", ""},
		{ErrNetworkDoubleSpend, http.StatusUnprocessableEntity, "network_double_spend", ""},
		{ErrNetworkUnconfirmed, http.StatusServiceUnavailable, "network_unconfirmed", "5"},
	} {
		t.Run(test.code, func(t *testing.T) {
			refusal, ok := DeclaredSubmitRefusal(test.err)
			if !ok {
				t.Fatal("error was not classified")
			}
			response := httptest.NewRecorder()
			WriteSubmitRefusal(response, refusal)
			var body SubmitRefusal
			if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			if response.Code != test.status || body.Status != "error" || body.Code != test.code || body.Description == "" || body.Error != body.Description {
				t.Fatalf("status=%d body=%+v", response.Code, body)
			}
			if got := response.Header().Get("Retry-After"); got != test.retryAfter {
				t.Fatalf("Retry-After=%q, want %q", got, test.retryAfter)
			}
		})
	}
}
