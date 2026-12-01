package gossip

import (
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/envelope"
)

func TestCatchUpCursorIsBoundFixedLengthAndRestartLocal(t *testing.T) {
	manager := NewManager(ManagerConfig{})
	after := envelope.PageCursor{Timestamp: 42, ID: strings.Repeat("a", 32)}
	first := manager.newCatchUpContinuation("requester", "topic", after)
	if first == nil {
		t.Fatal("cursor was not sealed")
	}
	second := manager.newCatchUpContinuation(strings.Repeat("b", 66), strings.Repeat("topic", 50), envelope.PageCursor{
		Timestamp: -7, ID: strings.Repeat("c", 32),
	})
	if second == nil || len(second.ID) != len(first.ID) {
		t.Fatalf("cursor lengths differ: %d and %d", len(first.ID), len(second.ID))
	}
	repeated := manager.newCatchUpContinuation("requester", "topic", after)
	if repeated == nil || len(repeated.ID) != len(first.ID) || repeated.ID == first.ID {
		t.Fatal("fresh nonce did not produce a distinct fixed-length cursor")
	}

	if page, next := manager.queryCatchUpPage("topic", 1, *first, "another-requester"); len(page) != 0 || next != nil {
		t.Fatalf("cross-requester replay opened: page=%v next=%v", page, next)
	}
	if page, next := manager.queryCatchUpPage("another-topic", 1, *first, "requester"); len(page) != 0 || next != nil {
		t.Fatalf("cross-topic replay opened: page=%v next=%v", page, next)
	}
	if _, ok := NewManager(ManagerConfig{}).resolveCatchUpCursor("requester", "topic", *first); ok {
		t.Fatal("cursor survived a process-key restart")
	}
	tampered := *first
	firstTokenByte := len(catchUpContinuationPrefix)
	if tampered.ID[firstTokenByte] == 'A' {
		tampered.ID = tampered.ID[:firstTokenByte] + "B" + tampered.ID[firstTokenByte+1:]
	} else {
		tampered.ID = tampered.ID[:firstTokenByte] + "A" + tampered.ID[firstTokenByte+1:]
	}
	if _, ok := manager.resolveCatchUpCursor("requester", "topic", tampered); ok {
		t.Fatal("tampered cursor opened")
	}
	for range 256 {
		cursor := manager.newCatchUpContinuation("requester", "topic", after)
		if cursor == nil {
			t.Fatal("cursor was not sealed")
		}
		nonCanonical := *cursor
		last := len(nonCanonical.ID) - 1
		nonCanonical.ID = nonCanonical.ID[:last] + string(nonCanonical.ID[last]+1)
		if _, ok := manager.resolveCatchUpCursor("requester", "topic", nonCanonical); ok {
			t.Fatal("non-canonical cursor opened")
		}
	}
	if resolved, ok := manager.resolveCatchUpCursor("requester", "topic", *first); !ok || resolved != after {
		t.Fatalf("honest cursor resolved to %+v, %t", resolved, ok)
	}
}
