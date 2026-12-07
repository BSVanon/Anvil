package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	filestorage "github.com/BSVanon/Anvil/internal/storage"
	"github.com/bsv-blockchain/go-sdk/overlay"
)

// A renewal holds the object's advert lock from before its charge to the end
// of its request, so a paid renewal is never refused after payment: a
// concurrent renewal is refused before it charges, and neither the expiry
// sweep nor an operator takedown removes the object from under it.

func (w *storageActionWallet) setAfterInternalize(hook func()) {
	w.mu.Lock()
	w.afterInternalize = hook
	w.mu.Unlock()
}

// renewalExtensions is how many 30-minute renewals the object carries over
// before.
func renewalExtensions(t *testing.T, f *storageUploadFixture, before filestorage.Object) int {
	t.Helper()
	after, ok, err := f.store.Get(before.ID)
	if err != nil || !ok {
		t.Fatalf("object after renewals: ok=%v err=%v", ok, err)
	}
	return int((after.Expiry - before.Expiry) / (30 * 60))
}

// Two paid renewals of one object, the first paid and paused before its paid
// callback, the second arriving meanwhile (and, if the lock were not held, its
// callback holding the overlay submit past the first one's lock wait): no
// payer gets a 500, and every payment kept is one extension applied.
func TestConcurrentPaidRenewalsNeverLosePaymentTo500(t *testing.T) {
	var holdSubmit atomic.Bool
	submitEntered, releaseSubmit := make(chan struct{}, 1), make(chan struct{})
	f := newPaidStorageFixtureWrapped(t, func(next filestorage.SubmitAdvert) filestorage.SubmitAdvert {
		return func(ctx context.Context, tagged overlay.TaggedBEEF) error {
			if holdSubmit.CompareAndSwap(true, false) {
				submitEntered <- struct{}{}
				<-releaseSubmit
			}
			return next(ctx, tagged)
		}
	})
	client := payingClient(t, brc105BuiltValid)
	_, before, uhrpURL := paidUpload(t, f, client, randomBytes(t, 4096))
	paidBefore := len(f.wallet.internalized())

	aPaid, releaseA := make(chan struct{}), make(chan struct{})
	var payments atomic.Int64
	f.wallet.setAfterInternalize(func() {
		switch payments.Add(1) {
		case 1:
			close(aPaid)
			<-releaseA
		case 2:
			holdSubmit.Store(true)
		}
	})
	type answer struct {
		status int
		body   map[string]any
	}
	renew := func() chan answer {
		done := make(chan answer, 1)
		go func() {
			status, _, body := renewFetch(t, f, client, uhrpURL, 30)
			done <- answer{status, body}
		}()
		return done
	}
	aDone := renew()
	select {
	case <-aPaid:
	case <-time.After(10 * time.Second):
		t.Fatal("the first renewal was never paid")
	}
	bDone := renew()
	var b answer
	bFinished := false
	select {
	case <-submitEntered:
	case b = <-bDone:
		bFinished = true
	case <-time.After(15 * time.Second):
		t.Fatal("the second renewal neither finished nor reached submit")
	}
	close(releaseA)
	if !bFinished {
		// The second renewal was charged and holds the overlay submit: the
		// first one's paid callback now waits for the lock past its limit.
		time.Sleep(filestorageRenewWait + 500*time.Millisecond)
		close(releaseSubmit)
		b = <-bDone
	}
	a := <-aDone
	for name, got := range map[string]answer{"first": a, "second": b} {
		if got.status != http.StatusOK && got.status != http.StatusServiceUnavailable {
			t.Fatalf("%s renewal = %d %#v, want 200 or a retryable 503", name, got.status, got.body)
		}
		if got.status == http.StatusServiceUnavailable && got.body["code"] != "ERR_STORAGE_BUSY" {
			t.Fatalf("%s renewal refused with %#v, want ERR_STORAGE_BUSY", name, got.body)
		}
	}
	paid := len(f.wallet.internalized()) - paidBefore
	if extended := renewalExtensions(t, f, before); extended != paid || paid < 1 {
		t.Fatalf("payments kept = %d, extensions applied = %d (first %d, second %d), want equal and at least one", paid, extended, a.status, b.status)
	}
}

// filestorageRenewWait is the store's wait for a held advert lock.
const filestorageRenewWait = 2 * time.Second

// An operator takedown marked after the payment was taken and before the paid
// callback runs does not lose the renewal: it answers 200 and extends, and
// the takedown completes once the request has released the object.
func TestPaidRenewalSurvivesTakedownMarkedAfterPayment(t *testing.T) {
	f := newPaidStorageFixtureWrapped(t, nil)
	client := payingClient(t, brc105BuiltValid)
	data := randomBytes(t, 4096)
	_, before, uhrpURL := paidUpload(t, f, client, data)
	sum := sha256.Sum256(data)
	f.wallet.setAfterInternalize(func() {
		if _, err := f.store.MarkTakedownsByHash(hex.EncodeToString(sum[:])); err != nil {
			t.Error(err)
		}
	})
	status, _, answer := renewFetch(t, f, client, uhrpURL, 30)
	if status != http.StatusOK || answer["newExpiryTime"] != float64(before.Expiry+30*60) {
		t.Fatalf("renewal with a takedown marked after payment = %d %#v, want 200 extending to %d", status, answer, before.Expiry+30*60)
	}
	deadline := time.Now().Add(15 * time.Second)
	for {
		runAdvertRetryPass(t, f)
		if _, ok, _ := f.store.Get(before.ID); !ok {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the takedown did not complete after the renewal released the object")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// A renewal that reserved the object, then a sweep tick after the object's
// old expiry has passed: the sweep skips the held object, so the paid renewal
// is answered, not lost.
func TestPaidRenewalHeldAcrossExpirySweepIsServed(t *testing.T) {
	f := newPaidStorageFixtureWrapped(t, nil)
	client := payingClient(t, brc105BuiltValid)
	_, before, uhrpURL := paidUpload(t, f, client, randomBytes(t, 4096))
	f.wallet.setAfterInternalize(func() {
		f.clock.Advance(time.Unix(before.Expiry, 0).Add(time.Minute).Sub(f.clock.Now()))
		if _, err := f.store.ExpireObjects(); err != nil {
			t.Error(err)
		}
	})
	status, _, answer := renewFetch(t, f, client, uhrpURL, 30)
	if status != http.StatusOK || answer["newExpiryTime"] != float64(before.Expiry+30*60) {
		t.Fatalf("renewal held across a sweep = %d %#v, want 200 extending to %d", status, answer, before.Expiry+30*60)
	}
	if after, ok, _ := f.store.Get(before.ID); !ok || after.Expiry != before.Expiry+30*60 {
		t.Fatalf("object after the sweep = %+v ok=%v, want it kept and extended", after, ok)
	}
}
