package gossip

import (
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/counters"
)

func forwardedTotal() uint64 {
	return counters.Default.Operator().Families[counters.MessagesForwarded].Total
}

func TestSuccessfulMessageForwardCountsAtSharedWriter(t *testing.T) {
	manager, target, received := newFloorWriterHarness(t, false)
	before := forwardedTotal()
	if sent := manager.sendPayloadToTargets([]byte("message"), []peerSendTarget{target}, sendMessage); sent != 1 {
		t.Fatalf("message sends = %d, want 1", sent)
	}
	select {
	case <-received:
	case <-time.After(time.Second):
		t.Fatal("message was not received")
	}
	if got := forwardedTotal(); got != before+1 {
		t.Fatalf("messages_forwarded total = %d, want %d", got, before+1)
	}

	if sent := manager.sendPayloadToTargets([]byte("ship"), []peerSendTarget{target}, sendSHIP); sent != 1 {
		t.Fatalf("non-message sends = %d, want 1", sent)
	}
	select {
	case <-received:
	case <-time.After(time.Second):
		t.Fatal("non-message payload was not received")
	}
	if got := forwardedTotal(); got != before+1 {
		t.Fatalf("non-message path changed messages_forwarded to %d", got)
	}
}
