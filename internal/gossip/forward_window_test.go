package gossip

import (
	"encoding/json"
	"log/slog"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/counters"
	"github.com/BSVanon/Anvil/internal/messaging"
)

func forwardStaleTotal() uint64 {
	return counters.Default.Operator().Families[counters.MessagesForwardStale].Total
}

// A forward is dropped only when it is signed longer ago than the
// acknowledgement window, max(ttl_seconds, 3600) seconds, on every row. Under a
// small ttl_seconds a forward signed two minutes ago is still held (it was
// dropped at ttl_seconds before), and an older one is dropped and counted.
func TestForwardWindowIsAnHourUnderASmallTTL(t *testing.T) {
	rows := []struct {
		name   string
		policy *MessagingPolicy // nil: the legacy no-policy row
	}{
		{"legacy", nil},
		{"home", &MessagingPolicy{ForwardCopyTTLSeconds: ttlPtr(86400), Home: stubHomeResolver{state: messaging.Home}}},
		{"unadvertised", &MessagingPolicy{ForwardCopyTTLSeconds: ttlPtr(86400), Home: stubHomeResolver{state: messaging.Unadvertised}}},
		{"elsewhere", &MessagingPolicy{ForwardCopyTTLSeconds: ttlPtr(86400), Home: stubHomeResolver{state: messaging.Elsewhere}}},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			store, err := messaging.NewStore(t.TempDir(), messaging.Options{TTLSeconds: 60})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = store.Close() })
			mgr := NewManager(ManagerConfig{Logger: slog.Default()})
			mgr.SetMsgStore(store)
			if row.policy != nil {
				mgr.SetMessagingPolicy(*row.policy)
			}
			origin, _ := newID(t)
			_, sender := newID(t)
			_, recipient := newID(t)
			forward := func(id string, age int64) {
				msg := &messaging.Message{
					MessageID: id, Sender: sender, Recipient: recipient,
					MessageBox: "box", Body: id, Timestamp: time.Now().Unix() - age,
				}
				raw, err := json.Marshal(originAttest(t, origin, msg))
				if err != nil {
					t.Fatal(err)
				}
				if err := mgr.onMsgForward("peer", raw); err != nil {
					t.Fatal(err)
				}
			}
			before := forwardStaleTotal()
			forward("two-minutes", 120) // the review's repro: dropped at ttl_seconds = 60 before
			forward("just-inside", 3590)
			forward("too-old", 3700)
			forward("timestamp-zero", time.Now().Unix()) // Timestamp 0
			held, _ := store.List(recipient, "box")
			got := map[string]bool{}
			for _, m := range held {
				got[m.MessageID] = true
			}
			if !got["two-minutes"] || !got["just-inside"] {
				t.Fatalf("held = %v, want the forwards signed 120 s and 3590 s ago", got)
			}
			if got["too-old"] || got["timestamp-zero"] {
				t.Fatalf("held = %v, want the forwards older than an hour and with Timestamp 0 dropped", got)
			}
			if delta := forwardStaleTotal() - before; delta != 2 {
				t.Fatalf("messages_forward_stale grew by %d, want 2 (one per age drop)", delta)
			}
		})
	}
}
