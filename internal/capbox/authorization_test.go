package capbox

import (
	"errors"
	"strings"
	"testing"
)

type authWorkCounts struct {
	decodes     int
	comparisons int
}

func TestAnonymousSendAuthorizationUsesFixedWork(t *testing.T) {
	h := newHarness(t, Options{BoxRatePerMinute: 10})
	owner := testOwner(t)
	one, _ := h.create(t, owner, QueueOptions{})
	revoked, revokedSecret := h.create(t, owner, QueueOptions{})
	if err := h.store.Revoke(owner, revoked.ID); err != nil {
		t.Fatal(err)
	}
	suspended, suspendedSecret := h.create(t, owner, QueueOptions{})
	if err := h.store.SuspendBox(suspended.ID); err != nil {
		t.Fatal(err)
	}
	four, _ := h.create(t, owner, QueueOptions{})
	for i := 0; i < maxSecretsPerBox-1; i++ {
		if _, _, err := h.store.Rotate(owner, four.ID); err != nil {
			t.Fatal(err)
		}
	}
	rate, rateSecret := h.create(t, owner, QueueOptions{RatePerMinute: ptr(1)})
	if err := h.send(rate.ID, rateSecret, "prime rate"); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name   string
		id     string
		secret string
		want   error
	}{
		{name: "unknown", id: strings.Repeat("cd", IDBytes), secret: "wrong", want: ErrRefused},
		{name: "revoked", id: revoked.ID, secret: revokedSecret, want: ErrRefused},
		{name: "suspended", id: suspended.ID, secret: suspendedSecret, want: ErrRefused},
		{name: "live one", id: one.ID, secret: "wrong", want: ErrRefused},
		{name: "live four", id: four.ID, secret: "wrong", want: ErrRefused},
		{name: "rate limited", id: rate.ID, secret: rateSecret, want: ErrRateLimited},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			counts := authWorkCounts{}
			h.store.testAuthWork = func(work authorizationWork) {
				switch work {
				case authorizationDecode:
					counts.decodes++
				case authorizationCompare:
					counts.comparisons++
				}
			}
			defer func() { h.store.testAuthWork = nil }()
			err := h.send(test.id, test.secret, "work")
			if !errors.Is(err, test.want) {
				t.Fatalf("error = %v, want %v", err, test.want)
			}
			if counts.decodes != 2 || counts.comparisons != maxSecretsPerBox {
				t.Fatalf("work = %+v, want 2 decodes and %d comparisons", counts, maxSecretsPerBox)
			}
		})
	}
}
