package api

import (
	"context"
	"errors"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/BSVanon/Anvil/internal/txrelay"
)

func TestAlreadyMinedPaymentResubmissionRemainsRefused(t *testing.T) {
	tx := buildSignedDirectPaymentTx(t, testPayeeScript(t), 100)
	ef, err := tx.EF()
	if err != nil {
		t.Fatal(err)
	}
	var statusQueries atomic.Int32
	arc := usePaymentTransport(t, func(request *http.Request) (*http.Response, error) {
		if request.Method == http.MethodGet {
			statusQueries.Add(1)
			return &http.Response{
				StatusCode: http.StatusNotFound,
				Header:     make(http.Header),
				Body:       http.NoBody,
			}, nil
		}
		return &http.Response{
			StatusCode: 462,
			Header:     make(http.Header),
			Body:       http.NoBody,
		}, nil
	})
	arc.SetStatusInfoFetcher(func(context.Context, string) ([]byte, error) {
		return []byte(`{"txid":"` + tx.TxID().String() + `","blockheight":10}`), nil
	})

	response, err := submitPaymentWithSlot(context.Background(), arc, ef)
	var refusal *txrelay.ARCHTTPError
	if response != nil || !errors.As(err, &refusal) || !refusal.Refused() {
		t.Fatalf("payment response=%+v error=%v, want refusal", response, err)
	}
	if statusQueries.Load() != 0 {
		t.Fatalf("payment submit made %d duplicate status queries", statusQueries.Load())
	}
}
