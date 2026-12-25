package api

import (
	"bytes"
	"encoding/base64"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/BSVanon/Anvil/internal/sidecar"
	"github.com/stretchr/testify/require"
)

// paidForwards is the paid forwards the side-car saw, with the satoshis the
// node told it were paid.
func paidForwards(sf *paidSidecarFixture) []string {
	var paid []string
	for _, call := range sf.stub.recorded() {
		if call.header.Get(sidecar.HeaderPaymentAccepted) == "true" {
			paid = append(paid, call.header.Get(sidecar.HeaderSatoshisPaid))
		}
	}
	return paid
}

// Item 3: a dynamic side-car's price is bound at the offer, to the prefix and
// the request scope, and the paid retry is never quoted again. When the
// side-car's quote or answer changes between the 402 and the paid retry, the
// payment is settled at the bound price before anything else, on both
// transports alike, and forwarded once; the side-car's answer, whatever it
// now is, is the one attempt the payment bought.
func TestDynamicSidecarChangeAfterTheOfferSettlesAtTheBoundPrice(t *testing.T) {
	for _, change := range []struct {
		name   string
		reply  func(http.ResponseWriter, sidecarCall)
		status int
		body   string
	}{
		{"quotes more", quoting("80"), http.StatusOK, "served"},
		{"quotes less", quoting("30"), http.StatusOK, "served"},
		{"stops quoting", nil, http.StatusOK, "served"},
		{"answers a failure", func(w http.ResponseWriter, call sidecarCall) {
			w.WriteHeader(http.StatusTeapot)
			_, _ = io.WriteString(w, "changed")
		}, http.StatusTeapot, "changed"},
	} {
		for _, transport := range []string{"header", "multipart"} {
			t.Run(change.name+"/"+transport, func(t *testing.T) {
				n, sf := newStep2SidecarNode(t, true)
				v := sdk411VectorOf(t, "sidecar-dynamic-plain", transport)
				customer := payingClient(t, brc105BuiltValid)
				client := n.sdkClient(t, customer)
				offer := client.send(v.Steps[0])
				require.Equal(t, http.StatusPaymentRequired, offer.status, offer.body)
				require.Equal(t, "50", offer.header.Get(headerBRC105Sats))
				payment, _ := sdk411Payment(t, customer, offer.header, n.nodeHex)
				sf.stub.setReply(change.reply)
				paid := client.send(v.Steps[1].withPayment(t, *v.Payment, payment))
				require.Equal(t, change.status, paid.status, paid.body)
				require.Contains(t, paid.body, change.body)
				require.Equal(t, int32(1), n.node.inserted.Load(), "settled before the side-car answered")
				require.Equal(t, []string{"50"}, paidForwards(sf), "forwarded once, at the bound price")
				again := client.send(v.Steps[1].withPayment(t, *v.Payment, payment))
				require.Equal(t, http.StatusBadRequest, again.status, again.body)
				require.Contains(t, again.body, "ERR_INVALID_DERIVATION_PREFIX")
				require.Len(t, paidForwards(sf), 1)
			})
		}
	}
}

// Item 3, recovery: the first paid attempt's insertion is uncertain, the
// side-car then quotes another price, and the other transport's retry of the
// same SDK call recovers the attempt at the price its record holds, the one
// bound at the offer, and forwards it once.
func TestDynamicSidecarRecoveryKeepsTheBoundPriceAfterARequote(t *testing.T) {
	for _, pair := range sdk411Transports {
		t.Run(pair[0]+"-first", func(t *testing.T) {
			n, sf := newStep2SidecarNode(t, true)
			first, second := sdk411VectorOf(t, "sidecar-dynamic-plain", pair[0]), sdk411VectorOf(t, "sidecar-dynamic-plain", pair[1])
			customer := payingClient(t, brc105BuiltValid)
			client := n.sdkClient(t, customer)
			offer := client.send(first.Steps[0])
			require.Equal(t, http.StatusPaymentRequired, offer.status, offer.body)
			payment, txid := sdk411Payment(t, customer, offer.header, n.nodeHex)
			n.node.failNext.Store(true)
			pending := client.send(first.Steps[1].withPayment(t, *first.Payment, payment))
			require.Equal(t, http.StatusServiceUnavailable, pending.status, pending.body)
			_, record, ok := n.srv.paymentGate.brc105.recovery.lookup(txid)
			require.True(t, ok)
			require.Equal(t, 50, record.Price)
			sf.stub.setReply(quoting("80"))
			recovered := client.send(second.Steps[1].withPayment(t, *second.Payment, payment))
			require.Equal(t, http.StatusOK, recovered.status, recovered.body)
			require.Equal(t, "50", recovered.header.Get(headerBRC105Paid))
			require.Equal(t, []string{"50"}, paidForwards(sf))
			require.Equal(t, int32(1), n.node.inserted.Load())
		})
	}
}

// Item 3, the operator's edit: lowering the entry's maximum below the bound
// price starts a new generation, so the prefix names a scope the entry no
// longer offers. Both transports refuse the paid retry alike, with the
// header transport's base answer (402, nothing settled, nothing forwarded):
// the edit, not the transport, decides. Fenced and documented
// (docs/operator/sidecars.md): edit a priced entry while no offer is out.
func TestDynamicSidecarEditedBelowTheBoundPriceAnswersBothTransportsAlike(t *testing.T) {
	answers := map[string]sdk411Reply{}
	for _, transport := range []string{"header", "multipart"} {
		n, sf := newStep2SidecarNode(t, true)
		v := sdk411VectorOf(t, "sidecar-dynamic-plain", transport)
		customer := payingClient(t, brc105BuiltValid)
		client := n.sdkClient(t, customer)
		offer := client.send(v.Steps[0])
		require.Equal(t, http.StatusPaymentRequired, offer.status, offer.body)
		payment, _ := sdk411Payment(t, customer, offer.header, n.nodeHex)
		entry, ok := n.srv.sidecars.Get("x")
		require.True(t, ok)
		entry.MaxPriceSats = 40
		require.NoError(t, n.srv.sidecars.Set(entry))
		require.Eventually(t, func() bool { return n.srv.sidecars.Healthy("x") }, 3e9, 5e6)
		paid := client.send(v.Steps[1].withPayment(t, *v.Payment, payment))
		require.Equal(t, http.StatusPaymentRequired, paid.status, paid.body)
		require.Zero(t, n.node.inserted.Load())
		require.Empty(t, paidForwards(sf))
		answers[transport] = paid
	}
	require.Equal(t, answers["header"].body, answers["multipart"].body)
}

// A signed payment form that reaches a side-car with no BRC-31 chain (an entry
// switched to auth=none after its offer) is refused, never unwrapped and never
// forwarded: the side-car sees no payment bytes. A signed form whose first
// part is not the payment, and an unsigned form, are forwarded as before.
func TestPublicSidecarNeverForwardsAPaymentForm(t *testing.T) {
	n, sf := newStep2SidecarNode(t, false)
	entry, ok := n.srv.sidecars.Get("x")
	require.True(t, ok)
	entry.Auth, entry.PriceSats = "none", 0
	require.NoError(t, n.srv.sidecars.Set(entry))
	require.Eventually(t, func() bool { return n.srv.sidecars.Healthy("x") }, 3e9, 5e6)
	v := sdk411VectorOf(t, "sidecar-fixed-plain", "multipart")
	customer := payingClient(t, brc105BuiltValid)
	offer := http.Header{}
	offer.Set(headerBRC105Prefix, "cHJlZml4")
	offer.Set(headerBRC105Sats, "410")
	payment, _ := sdk411Payment(t, customer, offer, n.nodeHex)
	form := v.Steps[1].withPayment(t, *v.Payment, payment)
	client := n.sdkClient(t, customer)
	refused := client.send(form)
	require.Equal(t, http.StatusBadRequest, refused.status, refused.body)
	require.Contains(t, refused.body, "ERR_MALFORMED_PAYMENT")
	require.Empty(t, sf.stub.recorded(), "no payment bytes reach the side-car")

	native := form
	native.Body = nil
	body := []byte("--b\r\nContent-Disposition: form-data; name=\"file\"\r\n\r\nx\r\n--b--\r\n")
	encoded := base64.StdEncoding.EncodeToString(body)
	native.Body = &encoded
	native.Headers = map[string]string{"content-type": "multipart/form-data; boundary=b"}
	forwarded := client.send(native)
	require.Equal(t, http.StatusOK, forwarded.status, forwarded.body)
	require.Len(t, sf.stub.recorded(), 1)
	require.Equal(t, body, sf.stub.recorded()[0].body)

	// An unsigned request is never a BRC-118 payment: its body is forwarded
	// as it was before, whatever its first part is named.
	unsigned := httptest.NewRequest(http.MethodPost, "/svc/x/items", bytes.NewReader(form.body(t)))
	unsigned.Header.Set("Content-Type", form.Headers["content-type"])
	rec := httptest.NewRecorder()
	n.handler.ServeHTTP(rec, unsigned)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Len(t, sf.stub.recorded(), 2)
	require.Equal(t, form.body(t), sf.stub.recorded()[1].body)
}
