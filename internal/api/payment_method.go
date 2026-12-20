package api

import "net/http"

type paymentMethod uint8

const (
	paymentMethodNone paymentMethod = iota
	paymentMethodBRC121
	paymentMethodBRC105
	paymentMethodDirect
)

// selectPaymentMethod selects the transaction credential after the channel check.
func selectPaymentMethod(r *http.Request, takesBRC121 bool) paymentMethod {
	if takesBRC121 {
		return paymentMethodBRC121
	}
	value := r.Header.Get(HeaderBSVPayment)
	if value == "" || r.Header.Get(HeaderX402Proof) != "" {
		return paymentMethodNone
	}
	if hasBRC105MultipartPayment(r) || isBRC105Payment(value) {
		return paymentMethodBRC105
	}
	return paymentMethodDirect
}
