package beefnorm

import (
	"errors"
	"testing"

	"github.com/BSVanon/Anvil/internal/beefnorm/beefnormtest"
)

func TestAtomicEnvelopeSentinels(t *testing.T) {
	tx := beefnormtest.Parent(99, 1, 1000)
	valid := beefnormtest.Atomic(tx, nil)
	nested := beefnormtest.Atomic(tx, valid)

	if _, err := Parse(valid[:20]); !errors.Is(err, ErrAtomicTooShort) {
		t.Fatalf("short Atomic BEEF error = %v, want ErrAtomicTooShort", err)
	}
	if _, err := Parse(nested); !errors.Is(err, ErrNestedAtomic) {
		t.Fatalf("nested Atomic BEEF error = %v, want ErrNestedAtomic", err)
	}
}
