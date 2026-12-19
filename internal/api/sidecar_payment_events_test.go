package api

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSidecarEventAtVerifiedPaymentGate(t *testing.T) {
	journal, read := sidecarEventProbe(t)
	srv := testServerWithPaymentGate(t, 100)
	srv.SetSidecarPaymentEvents(journal)
	challenge := getChallenge(t, srv, http.MethodGet, "/status")
	proof := buildProof(t, challenge, 200, testPayeeScript(t))
	paid := httptest.NewRequest(http.MethodGet, "/status?token=event-redaction-check", nil)
	paid.Header.Set(HeaderBSVPayment, proof)
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, paid)
	require.Equal(t, http.StatusOK, w.Code)
	encoded := w.Header().Get(HeaderX402Receipt)
	receiptBytes, err := base64.RawURLEncoding.DecodeString(encoded)
	require.NoError(t, err)
	var receipt X402Receipt
	require.NoError(t, json.Unmarshal(receiptBytes, &receipt))

	requirePaymentEvent(t, read(), "/status", receipt.Satoshis, receipt.TxID)
}
