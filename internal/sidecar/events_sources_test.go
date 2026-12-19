package sidecar

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// A payment on a side-car's own /svc/ route is not reported; a payment on a
// node route right after it is, so the skipped one is not merely late.
func TestPaymentOnSvcRouteIsNotRecorded(t *testing.T) {
	f := eventControl(t, "payment.received")
	j := f.journal
	svc := httptest.NewRequest(http.MethodGet, "/svc/demo/thing", nil)
	svc.Pattern = "GET /svc/demo/thing"
	j.RecordPayment(svc, 50, "svc-payment")
	node := httptest.NewRequest(http.MethodGet, "/status", nil)
	node.Pattern = "GET /status"
	j.RecordPayment(node, 60, "node-payment")
	waitForSeq(t, j, 1)
	time.Sleep(50 * time.Millisecond)
	w := f.request(t, "", 1)
	require.Equal(t, http.StatusOK, w.Code)
	require.Contains(t, w.Body.String(), "node-payment")
	require.NotContains(t, w.Body.String(), "svc-payment")
	require.Contains(t, w.Body.String(), `"next":1`)
}
