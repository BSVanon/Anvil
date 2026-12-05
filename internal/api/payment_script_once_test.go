package api

import (
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

// A derived script is bound to the request binding it was issued for and
// admits exactly one payment at the gate: with two challenges out on one
// route, the first's script is accepted once on a later request, another
// transaction to it is refused exactly like a script the node never issued,
// and the second challenge's script still admits its one payment.
func TestDirectScriptAdmitsOnePaymentAtTheGate(t *testing.T) {
	pg, _ := directPrivacyGate(t, false)
	first := directOffer(t, pg)
	second := directOffer(t, pg)

	accepted := serveGate(pg, http.MethodGet, "/paid", HeaderBSVPayment,
		signedEFPaying(t, paidOut{script: first.PayeeLockingScriptHex, sats: 100}))
	if accepted.Code != http.StatusOK {
		t.Fatalf("first payment to the first challenge's script = %d: %s", accepted.Code, accepted.Body.String())
	}
	again := serveGate(pg, http.MethodGet, "/paid", HeaderBSVPayment,
		signedEFPaying(t, paidOut{script: first.PayeeLockingScriptHex, sats: 100}))
	wrongScript := serveGate(pg, http.MethodGet, "/paid", HeaderBSVPayment,
		signedEFPaying(t, paidOut{script: "76a914000000000000000000000000000000000000000088ac", sats: 100}))
	if again.Code == http.StatusOK || again.Code != wrongScript.Code || again.Body.String() != wrongScript.Body.String() {
		t.Fatalf("second transaction to a used script must be refused like an unknown script: again=%d %s wrong=%d %s",
			again.Code, again.Body.String(), wrongScript.Code, wrongScript.Body.String())
	}

	other := serveGate(pg, http.MethodGet, "/paid", HeaderBSVPayment,
		signedEFPaying(t, paidOut{script: second.PayeeLockingScriptHex, sats: 100}))
	if other.Code != http.StatusOK {
		t.Fatalf("second challenge's script = %d: %s", other.Code, other.Body.String())
	}
}

// Payments racing to one live script are admitted once: the script is claimed
// durably before ARC is asked, so only one transaction reaches acceptance.
func TestConcurrentPaymentsToOneScriptAdmitOne(t *testing.T) {
	pg, _ := directPrivacyGate(t, false)
	offer := directOffer(t, pg)
	const racers = 4
	payments := make([]string, racers)
	for i := range payments {
		payments[i] = signedEFPaying(t, paidOut{script: offer.PayeeLockingScriptHex, sats: 100})
	}
	codes := make([]int, racers)
	answers := make([]*httptest.ResponseRecorder, racers)
	var start, done sync.WaitGroup
	start.Add(1)
	for i := range payments {
		done.Add(1)
		go func(i int) {
			defer done.Done()
			start.Wait()
			answers[i] = serveGate(pg, http.MethodGet, "/paid", HeaderBSVPayment, payments[i])
			codes[i] = answers[i].Code
		}(i)
	}
	start.Done()
	done.Wait()
	admitted := 0
	for _, code := range codes {
		if code == http.StatusOK {
			admitted++
		}
	}
	if admitted != 1 {
		t.Fatalf("racing payments to one script admitted %d times (codes %v), want once", admitted, codes)
	}
	// Every loser is answered exactly like a script the node never issued:
	// the same 402 status and the same body, so a racer learns nothing about
	// the script's existence or the winner.
	unknown := serveGate(pg, http.MethodGet, "/paid", HeaderBSVPayment,
		signedEFPaying(t, paidOut{script: "76a914000000000000000000000000000000000000000088ac", sats: 100}))
	if unknown.Code != http.StatusPaymentRequired {
		t.Fatalf("unknown script = %d %s, want 402", unknown.Code, unknown.Body.String())
	}
	for i, answer := range answers {
		if answer.Code == http.StatusOK {
			continue
		}
		if answer.Code != unknown.Code || answer.Body.String() != unknown.Body.String() {
			t.Fatalf("loser %d = %d %s, want the unknown-script answer %d %s", i, answer.Code, answer.Body.String(), unknown.Code, unknown.Body.String())
		}
	}
}
