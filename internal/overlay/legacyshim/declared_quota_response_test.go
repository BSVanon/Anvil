package legacyshim

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/v3engine"
)

func TestDeclaredQuotaRefusalUsesStableCodedResponse(t *testing.T) {
	shim := &Shim{Engine: &scriptedEngine{submitErr: v3engine.ErrDeclaredStorageFull}}
	req, response := submitReq("tm_neutral")
	shim.Submit(response, req)
	var body struct {
		Status, Code, Description, Error string
	}
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if response.Code != http.StatusInsufficientStorage || body.Status != "error" || body.Code != "topic_storage_full" || body.Description != "Declared topic storage quota is full." || body.Error != body.Description {
		t.Fatalf("quota-full response=%d %+v", response.Code, body)
	}
	if bytes.Contains(response.Body.Bytes(), []byte("declared topic stored-bytes quota exceeded")) {
		t.Fatalf("quota-full response leaked raw error: %s", response.Body.String())
	}
}

func TestDeclaredRefusalsUseCanonicalBodyOnLegacyRoute(t *testing.T) {
	for _, test := range []struct {
		err    error
		code   string
		status int
	}{
		{v3engine.ErrTopicMultipleMatches, "topic_multiple_matches", http.StatusUnprocessableEntity},
		{v3engine.ErrTopicTxBEEFTooLarge, "topic_tx_beef_too_large", http.StatusUnprocessableEntity},
		{v3engine.ErrNetworkRejected, "network_rejected", http.StatusUnprocessableEntity},
		{v3engine.ErrNetworkDoubleSpend, "network_double_spend", http.StatusUnprocessableEntity},
		{v3engine.ErrNetworkUnconfirmed, "network_unconfirmed", http.StatusServiceUnavailable},
	} {
		t.Run(test.code, func(t *testing.T) {
			shim := &Shim{Engine: &scriptedEngine{submitErr: test.err}}
			req, response := submitReq("tm_neutral")
			shim.Submit(response, req)

			refusal, ok := v3engine.DeclaredSubmitRefusal(test.err)
			if !ok {
				t.Fatal("refusal was not classified")
			}
			canonical := httptest.NewRecorder()
			v3engine.WriteSubmitRefusal(canonical, refusal)
			if response.Code != test.status || !bytes.Equal(response.Body.Bytes(), canonical.Body.Bytes()) {
				t.Fatalf("legacy=%d %q canonical=%d %q", response.Code, response.Body.Bytes(), canonical.Code, canonical.Body.Bytes())
			}
			if test.err == v3engine.ErrNetworkUnconfirmed && response.Header().Get("Retry-After") != "5" {
				t.Fatalf("Retry-After=%q, want 5", response.Header().Get("Retry-After"))
			}
		})
	}
}
