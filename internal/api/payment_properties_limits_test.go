package api

import (
	"context"
	"errors"
	"net/http"
	"sync/atomic"
	"testing"
)

// All unauthenticated payment work has a hard admission limit. This test
// fills the direct-payment ARC-submit slot pool concurrently, then exercises
// success, refusal, ambiguity and malformed exits and proves the admission
// is returned every time.
//
// Three sibling subtests predated the removed X402-Proof scheme and were
// dropped with it, each for machinery the scheme alone used:
//   - "proof attempts" capped how many unresolved proofs one outstanding
//     challenge could have at once (pendingChallenge.attempts); challenges
//     and proofs are both gone.
//   - "payment body slots" capped how many request bodies the gate itself
//     would read and pace at once; the gate read a body only to hash it for
//     the scheme's challenge binding (payment_bodyread.go, removed with the
//     scheme) and reads no body on any surviving path.
//   - "nonce mint slots" capped how many wallet nonce-mint calls could run
//     at once; nonce minting no longer exists.
func TestPaymentPropertyConcurrencyLimitsReleaseOnEveryExit(t *testing.T) {
	t.Run("direct submit slots", func(t *testing.T) {
		old := directPaymentSubmitSlots
		directPaymentSubmitSlots = make(chan struct{}, 2)
		t.Cleanup(func() { directPaymentSubmitSlots = old })
		entered, unblock := make(chan struct{}, 2), make(chan struct{})
		var fail atomic.Bool
		arc := usePaymentTransport(t, func(r *http.Request) (*http.Response, error) {
			if fail.Load() {
				return nil, errors.New("ARC reply lost")
			}
			entered <- struct{}{}
			<-unblock
			return arcJSONResponse(t, r, "SEEN_ON_NETWORK"), nil
		})
		pg := NewPaymentGate(PaymentGateConfig{PriceSats: 100, PayeeScriptHex: testPayeeScript(t), ARCClient: arc})
		payees := []Payee{{Role: "infrastructure", LockingScriptHex: testPayeeScript(t), AmountSats: 100}}
		const callers = 10
		payments := make([]string, callers)
		for i := range payments {
			payments[i] = signedEFPaying(t, paidOut{testPayeeScript(t), uint64(100 + i)})
		}
		results := make(chan error, callers)
		for _, payment := range payments {
			go func() {
				_, err := pg.verifyDirectPayment(context.Background(), payment, payees)
				results <- err
			}()
		}
		<-entered
		<-entered
		if len(directPaymentSubmitSlots) != 2 {
			t.Fatalf("held %d direct slots, want 2", len(directPaymentSubmitSlots))
		}
		busy := 0
		for i := 0; i < callers-2; i++ {
			err := <-results
			if errors.Is(err, errDirectPaymentSubmitsBusy) {
				busy++
			} else {
				t.Fatalf("direct submit: %v", err)
			}
		}
		close(unblock)
		accepted := 0
		for i := 0; i < 2; i++ {
			if err := <-results; err != nil {
				t.Fatalf("admitted direct submit: %v", err)
			}
			accepted++
		}
		if accepted != 2 || busy != callers-2 || len(directPaymentSubmitSlots) != 0 {
			t.Fatalf("accepted %d, busy %d, slots held %d", accepted, busy, len(directPaymentSubmitSlots))
		}

		if _, err := pg.verifyDirectPayment(context.Background(), "bad", payees); err == nil || len(directPaymentSubmitSlots) != 0 {
			t.Fatalf("malformed exit retained a slot: %v", err)
		}
		fail.Store(true)
		retry := signedEFPaying(t, paidOut{testPayeeScript(t), 100})
		if _, err := pg.verifyDirectPayment(context.Background(), retry, payees); err == nil || len(directPaymentSubmitSlots) != 0 {
			t.Fatalf("ARC failure retained a slot: %v", err)
		}
		fail.Store(false)
		if _, err := pg.verifyDirectPayment(context.Background(), retry, payees); err != nil || len(directPaymentSubmitSlots) != 0 {
			t.Fatalf("success retained a slot: %v", err)
		}
	})
}
