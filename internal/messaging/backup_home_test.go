package messaging

import (
	"context"
	"errors"
	"sort"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/envelope"
)

func TestBackupHomePeerCapDoesNotRefuseRecordAndStaleVersion(t *testing.T) {
	self, peerA, peerB := privateHomeKey(t), privateHomeKey(t), privateHomeKey(t)
	store, err := NewStore(t.TempDir(), Options{TTLSeconds: 3600})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	registry := NewPrivateHomeStore(store, PrivateHomeOptions{
		MaxMembers: 10, MaxTTL: 3600, AllowAnyHome: true,
		OwnIdentity: privateHomeKeyHex(self),
	})
	now := time.Now()
	homesA := []string{privateHomeKeyHex(self), privateHomeKeyHex(peerA)}
	sort.Strings(homesA)
	member := privateHomeKey(t)
	first := signPrivateHome(t, member, PrivateHomeRecord{
		Kind: PrivateHomeClaim, Member: privateHomeKeyHex(member), Homes: homesA,
		IssuedAt: now.UnixMilli(), ExpiresAt: now.Add(time.Hour).Unix(),
	})
	if err := registry.Apply(context.Background(), first); err != nil {
		t.Fatal(err)
	}
	newer := signPrivateHome(t, member, PrivateHomeRecord{
		Kind: PrivateHomeClaim, Member: privateHomeKeyHex(member), Homes: homesA,
		IssuedAt: first.IssuedAt + 1, ExpiresAt: first.ExpiresAt,
	})
	if err := registry.Apply(context.Background(), newer); err != nil {
		t.Fatal(err)
	}
	homesB := []string{privateHomeKeyHex(self), privateHomeKeyHex(peerB)}
	sort.Strings(homesB)
	other := privateHomeKey(t)
	overCap := signPrivateHome(t, other, PrivateHomeRecord{
		Kind: PrivateHomeClaim, Member: privateHomeKeyHex(other), Homes: homesB,
		IssuedAt: now.UnixMilli() + 1, ExpiresAt: now.Add(time.Hour).Unix(),
	})
	if err := registry.Apply(context.Background(), overCap); err != nil {
		t.Fatalf("record above connection cap was refused: %v", err)
	}
	stale := first
	if err := registry.Apply(context.Background(), stale); !errors.Is(err, ErrPrivateHomeStale) {
		t.Fatalf("stale apply = %v", err)
	}
	if current, ok, err := registry.Current(first.Member); err != nil || !ok || current.IssuedAt != newer.IssuedAt {
		t.Fatalf("current after stale apply = %+v, %v, %v", current, ok, err)
	}
}

func TestHomeMessageCopyDeduplicatesByIDAndUsesInboxQuota(t *testing.T) {
	recipient, sender := privateHomeKeyHex(privateHomeKey(t)), privateHomeKeyHex(privateHomeKey(t))
	s, err := NewStore(t.TempDir(), Options{TTLSeconds: 3600, MaxInboxMessages: 1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	copy := HomeMessageCopy{Message: Message{
		MessageID: "same-id", Sender: sender, Recipient: recipient, MessageBox: "inbox", Body: "opaque", Timestamp: 1,
	}, AttestedBy: privateHomeKeyHex(privateHomeKey(t)), EgressFloor: envelope.EgressPublicOK}
	if stored, err := s.DeliverHomeMessageCopy(copy); err != nil || !stored {
		t.Fatalf("first copy = %v, %v", stored, err)
	}
	direct := copy.Message
	if _, err := s.Send(&direct, privateHomeKeyHex(privateHomeKey(t))); err != nil {
		t.Fatalf("same ID direct send = %v", err)
	}
	if got, _ := s.List(recipient, "inbox"); len(got) != 1 {
		t.Fatalf("deduplicated messages = %d, want 1", len(got))
	}
	second := copy
	second.MessageID, second.Body = "over-quota", "other"
	if _, err := s.DeliverHomeMessageCopy(second); !errors.Is(err, ErrInboxQuota) {
		t.Fatalf("catch-up quota error = %v", err)
	}
}
