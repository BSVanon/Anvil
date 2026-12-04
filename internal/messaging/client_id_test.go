package messaging

import (
	"errors"
	"strings"
	"testing"
)

func TestSendKeepsClientIDAndRefusesRepeat(t *testing.T) {
	s, err := NewStore(t.TempDir(), Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	const sender = "02" + "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	recipients := []string{testIdentity(t), testIdentity(t)}

	id, err := s.Send(&Message{Sender: sender, Recipient: recipients[0], MessageBox: "b", Body: "x", MessageID: "mine"}, "")
	if err != nil || id != "mine" {
		t.Fatalf("Send = %q, %v", id, err)
	}
	if got, err := s.List(recipients[0], "b"); err != nil || len(got) != 1 || got[0].MessageID != "mine" {
		t.Fatalf("List = %v, %v", got, err)
	}
	if got, _ := s.List(recipients[1], "b"); len(got) != 0 {
		t.Fatal("an id held by one inbox must not read as held by another")
	}
	_, err = s.Send(&Message{Sender: sender, Recipient: recipients[0], MessageBox: "b", Body: "y", MessageID: "mine"}, "")
	if !errors.Is(err, ErrDuplicateMessage) {
		t.Fatalf("repeat = %v, want ErrDuplicateMessage", err)
	}
	if _, err := s.Send(&Message{Sender: sender, Recipient: recipients[1], MessageBox: "b", Body: "y", MessageID: "mine"}, ""); err != nil {
		t.Fatalf("same id, other inbox: %v", err)
	}
	for _, bad := range []string{"has space", strings.Repeat("x", 257), "tab\there"} {
		if _, err := s.Send(&Message{Sender: sender, Recipient: recipients[0], MessageBox: "b", Body: "y", MessageID: bad}, ""); !errors.Is(err, ErrInvalidMessageID) {
			t.Fatalf("id %q = %v, want ErrInvalidMessageID", bad, err)
		}
	}
}
