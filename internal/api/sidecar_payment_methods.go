package api

import (
	"net/http"

	"github.com/BSVanon/Anvil/internal/sidecar"
)

type sidecarPaymentMethods uint8

const (
	sidecarDirect sidecarPaymentMethods = 1 << iota
	sidecarBRC121
	sidecarBRC105
)

// sidecarPaymentCapabilities is shared by admission and discovery. Discovery
// checks whether the entry supports authenticated callers, while admission
// checks the identity of the caller making this request.
func (pg *PaymentGate) sidecarPaymentCapabilities(price int64, authenticated, dynamic bool) sidecarPaymentMethods {
	if pg == nil || pg.payeeScriptHex == "" || price <= 0 || int64(int(price)) != price {
		return 0
	}
	var methods sidecarPaymentMethods
	if authenticated && pg.brc105 != nil {
		methods |= sidecarBRC105
	}
	if !dynamic && pg.arcClient != nil {
		methods |= sidecarDirect
		if pg.brc121 != nil {
			methods |= sidecarBRC121
		}
	}
	return methods
}

func (pg *PaymentGate) sidecarPaymentReadiness(methods sidecarPaymentMethods) (ready, offers sidecarPaymentMethods) {
	if methods == 0 || !pg.directPaymentReplayAvailable() || !pg.replays.ready() {
		return 0, 0
	}
	if methods&sidecarDirect != 0 && !pg.recoveries.ready() {
		methods &^= sidecarDirect
	}
	// A recovery store that can record no payment (full, read-only, or a file
	// in place of its directory) drops BRC-105 from the offer.
	if methods&sidecarBRC105 != 0 && pg.brc105.prefixes.ready() != nil {
		methods &^= sidecarBRC105
	}
	if methods&sidecarBRC105 != 0 {
		if _, ok := pg.brc105.recovery.canRecord(); !ok {
			methods &^= sidecarBRC105
		}
	}
	offers = methods
	if offers&sidecarBRC105 != 0 && !pg.brc105.prefixes.hasIssueCapacity() {
		offers &^= sidecarBRC105
	}
	if methods&sidecarBRC121 != 0 {
		if pg.brc121HeadersReady() {
			// A BRC-121 route normally advertises BRC-121 in place of the
			// direct offer. A full journal can't switch what it advertises.
			offers &^= sidecarDirect
			if !pg.brc121.journal.ready() {
				methods &^= sidecarBRC121
				offers &^= sidecarBRC121
			}
		} else {
			methods &^= sidecarBRC121
			offers &^= sidecarBRC121
		}
	}
	return methods, offers
}

func sidecarPaymentMethod(r *http.Request) sidecarPaymentMethods {
	if r.Header.Get(headerBRC121Beef) != "" {
		return sidecarBRC121
	}
	payment := r.Header.Get(HeaderBSVPayment)
	if payment == "" || r.Header.Get(HeaderX402Proof) != "" {
		return 0
	}
	if isBRC105Payment(payment) {
		return sidecarBRC105
	}
	return sidecarDirect
}

func (pg *PaymentGate) issueSidecarPaymentOffer(w http.ResponseWriter, r *http.Request, payees []Payee) {
	methods := sidecarRequestOf(r).offers
	// Stage the BRC-105 headers until a combined direct offer succeeds.
	// Otherwise a failed address write would leak a payable prefix on a 503.
	capture := newBRC105ResponseCapture()
	issued := false
	if methods&sidecarBRC105 != 0 {
		// An offer that cannot be recorded is not issued; the side-car's own
		// 503 below answers it, as when the recovery store is full.
		issued, _ = pg.addBRC105Offer(capture, r)
	}
	if methods&sidecarBRC121 != 0 {
		copyBRC105Offer(w.Header(), capture.header)
		pg.issueBRC121Offer(w, pg.requestPrice(r))
		return
	}
	if methods&sidecarDirect != 0 {
		if pg.issueSidecarDirectOffer(w, r, payees, capture.header) {
			return
		}
	}
	if issued {
		copyBRC105Offer(w.Header(), capture.header)
		writeCodedError(w, http.StatusPaymentRequired, codePaymentRequired, "Payment is required for this sidecar request.")
		return
	}
	writeSidecarPaymentUnavailable(w)
}

// copyBRC105Offer copies a staged BRC-105 offer: its three headers and, when
// the offer named one, its transport advertisement.
func copyBRC105Offer(dst, src http.Header) {
	for _, name := range []string{headerBRC105Version, headerBRC105Sats, headerBRC105Prefix} {
		if value := src.Get(name); value != "" {
			dst.Set(name, value)
		}
	}
	if transports := src.Get(headerBRC105Transports); transports != "" && src.Get(headerBRC105Prefix) != "" {
		setBRC105Transports(dst, transports)
	}
}

func (pg *PaymentGate) issueSidecarDirectOffer(w http.ResponseWriter, r *http.Request, payees []Payee, brc105 http.Header) bool {
	capture := newBRC105ResponseCapture()
	pg.issueDirectPaymentOffer(capture, r, payees, codePaymentRequired, "")
	if capture.status != http.StatusPaymentRequired {
		return false
	}
	copyBRC105Offer(w.Header(), brc105)
	for name, values := range capture.header {
		w.Header()[name] = values
	}
	w.WriteHeader(capture.status)
	_, _ = w.Write(capture.body.Bytes())
	return true
}

func sidecarListingPrice(e sidecar.Entry) int64 {
	if e.Pricing == sidecar.PricingSidecar {
		return e.MaxPriceSats
	}
	return e.PriceSats
}
