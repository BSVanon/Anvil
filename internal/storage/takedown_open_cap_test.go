package storage

import (
	"errors"
	"fmt"
	"testing"
)

// The per-object cap on kept revocation references is checked before the
// wallet creates an action, so a refusal never leaves a created action behind.
func TestTakedownOpenCapRefusesBeforeCreateAndKeepsKnownOutpoints(t *testing.T) {
	s, _ := newTestStore(t, nil)
	obj := putBytes(t, s, []byte("cap object"), "")
	for i := 0; i < maxTakedownOpenActions; i++ {
		if err := s.checkTakedownOpenRoom(obj.ID, fmt.Sprintf("tx:%d", i)); err != nil {
			t.Fatalf("room refused at %d kept: %v", i, err)
		}
		if err := s.keepTakedownOpenAction(obj.ID, fmt.Sprintf("tx:%d", i), "ref"); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.checkTakedownOpenRoom(obj.ID, "tx:new"); !errors.Is(err, errTooManyOpenActions) {
		t.Fatalf("new outpoint at the cap = %v, want the cap refusal", err)
	}
	if err := s.checkTakedownOpenRoom(obj.ID, "tx:3"); err != nil {
		t.Fatalf("an outpoint already kept is refused at the cap: %v", err)
	}
	if err := s.keepTakedownOpenAction(obj.ID, "tx:3", "ref2"); err != nil {
		t.Fatalf("re-keeping a kept outpoint at the cap: %v", err)
	}
	if err := s.keepTakedownOpenAction(obj.ID, "tx:new", "ref"); !errors.Is(err, errTooManyOpenActions) {
		t.Fatalf("keep past the cap = %v, want the cap refusal", err)
	}
}
