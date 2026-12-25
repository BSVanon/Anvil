package routeguard

import (
	"errors"
	"fmt"
	"testing"

	"github.com/BSVanon/Anvil/internal/beefscan"
)

func TestPublicSentinelsRemainIdentifiableWhenWrapped(t *testing.T) {
	for _, sentinel := range []error{
		ErrBusy,
		ErrReadTimeout,
		ErrValidationBudget,
		ErrOverPool,
		ErrMalformedScript,
		beefscan.ErrTooComplex,
	} {
		wrapped := fmt.Errorf("x: %w", sentinel)
		if !errors.Is(wrapped, sentinel) {
			t.Errorf("errors.Is(%v, %v) = false", wrapped, sentinel)
		}
	}
}
