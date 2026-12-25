package api

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/overlay/routeguard"
	"github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/stretchr/testify/require"
)

// Item 4a (N1): a header-paid signed /broadcast is read under the 10 MiB the
// handler takes, with the parse allowance, declared and chunked, as its form
// is, whatever the payment method: the handler runs holding 8n plus the parse
// headroom for n bytes. A longer body is refused with 413 at the read, before
// any payment step runs. An unpaid signed request keeps the plain weight.
func TestHeaderPaidBroadcastHoldsTheParseAllowance(t *testing.T) {
	guard := routeguard.New(defaultGuardPool, 1, 1, 20*time.Millisecond)
	srv := &Server{brc31BodyGuard: guard}
	held, reached := int64(-1), false
	handler := srv.boundBRC31Body(nil, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		held, reached = guard.Reserved(), true
		w.WriteHeader(http.StatusNoContent)
	}))
	paidRoute := brc31TxRoute(false).route
	paidRoute.MaxBody, paidRoute.BEEFParse = maxBroadcastBody, true
	plainRoute := brc31TxRoute(false).route
	body := bytes.Repeat([]byte{0xbe}, 64<<10)
	send := func(payment map[string]string, body []byte, chunked bool) *httptest.ResponseRecorder {
		held, reached = -1, false
		req := httptest.NewRequest(http.MethodPost, "/broadcast", bytes.NewReader(body))
		req.Pattern = "POST /broadcast"
		req.Header.Set("Content-Type", "application/octet-stream")
		req.Header.Set("X-BSV-Auth-Version", "0.1")
		for name, value := range payment {
			req.Header.Set(name, value)
		}
		if chunked {
			req.ContentLength = -1
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		require.Zero(t, guard.Reserved())
		return w
	}
	for name, payment := range map[string]map[string]string{
		"BRC-105":  {HeaderBSVPayment: `{"derivationPrefix":"p","derivationSuffix":"s","transaction":"AA=="}`},
		"direct":   {HeaderBSVPayment: "0100000000"},
		"BRC-121":  {headerBRC121Beef: "AA=="},
		"channel":  {headerChannelID: "c"},
		"unsigned": nil,
	} {
		for _, chunked := range []bool{false, true} {
			w := send(payment, body, chunked)
			require.Equal(t, http.StatusNoContent, w.Code, "%s chunked=%v %s", name, chunked, w.Body.String())
			route := paidRoute
			if payment == nil {
				route = plainRoute
			}
			want, _ := route.Reservation(int64(len(body)))
			require.Equal(t, want, held, "%s chunked=%v: the reservation the handler runs under", name, chunked)
		}
	}
	over := bytes.Repeat([]byte{0xbe}, maxBroadcastBody+1)
	for _, chunked := range []bool{false, true} {
		w := send(map[string]string{HeaderBSVPayment: "0100000000"}, over, chunked)
		require.Equal(t, http.StatusRequestEntityTooLarge, w.Code, "chunked=%v", chunked)
		require.False(t, reached, "refused at the read, before the payment step")
	}
	most, _ := paidRoute.Reservation(maxBroadcastBody)
	require.LessOrEqual(t, most, int64(defaultGuardPool), "the header-paid /broadcast bound fits the guard pool")
}

// reservedProbeWallet records what the request's guard ticket holds when the
// payment gate binds the payer identity: the offer's step after the pre-offer
// checks.
type reservedProbeWallet struct {
	wallet.Interface
	seen atomic.Int64
}

func (w *reservedProbeWallet) CreateHMAC(ctx context.Context, args wallet.CreateHMACArgs, originator string) (*wallet.CreateHMACResult, error) {
	if ticket, ok := routeguard.ResponseTicket(ctx); ok {
		w.seen.Store(ticket.Reserved())
	}
	return w.Interface.CreateHMAC(ctx, args, originator)
}

// Item 4d (NIT 5): the parse headroom the pre-offer BEEF parse reserves is
// returned before the offer goes on: the next step runs holding only the
// body read's weight. Without the early Unreserve it would still hold the
// headroom (the ticket's Close would free it only at the request's end).
func TestPreOfferParseReturnsItsHeadroomBeforeTheNextStep(t *testing.T) {
	f, _ := newSDK411Fixture(t)
	probe := &reservedProbeWallet{Interface: f.srv.paymentGate.brc105.wallet}
	probe.seen.Store(-1)
	f.srv.paymentGate.brc105.wallet = probe
	v := sdk411VectorOf(t, "broadcast-raw", "header")
	client := newSDK411Client(t, payingClient(t, brc105BuiltValid), f.client, "https://storage.invalid", f.nodeHex)
	offer := client.send(v.Steps[0])
	require.Equal(t, http.StatusPaymentRequired, offer.status, offer.body)
	plain, _ := brc31TxRoute(false).route.Reservation(int64(len(v.Steps[0].body(t))))
	require.Equal(t, plain, probe.seen.Load(), "the next step holds the read's weight only")
}
