package messaging

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestTollReceiptIsStoredListedAndNeverOnGossipMessage(t *testing.T) {
	s := testStore(t, Options{TTLSeconds: 3600})
	sender, recipient := testIdentity(t), testIdentity(t)
	receipt := &TollReceipt{
		TxID: strings.Repeat("ab", 32), Vout: 2, Satoshis: 25,
		DerivationPrefix: "cHJlZml4", DerivationSuffix: "c3VmZml4", SenderIdentityKey: "02" + strings.Repeat("11", 32),
	}
	if _, err := s.SendWithToll(&Message{Sender: sender, Recipient: recipient, MessageBox: "q", Body: "paid"}, testIdentity(t), receipt); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Send(&Message{Sender: sender, Recipient: recipient, MessageBox: "q", Body: "plain"}, testIdentity(t)); err != nil {
		t.Fatal(err)
	}
	msgs, err := s.List(recipient, "q")
	if err != nil || len(msgs) != 2 {
		t.Fatalf("list = %d %v", len(msgs), err)
	}
	if msgs[0].Toll == nil || *msgs[0].Toll != *receipt {
		t.Fatalf("receipt after round trip = %+v", msgs[0].Toll)
	}
	if msgs[1].Toll != nil {
		t.Fatalf("plain message carries a receipt: %+v", msgs[1].Toll)
	}
	raw, _ := json.Marshal(msgs[0])
	if !strings.Contains(string(raw), `"toll":{"txid":"`+receipt.TxID+`"`) {
		t.Fatalf("listed JSON lacks the receipt: %s", raw)
	}
	wire, _ := json.Marshal(&Message{Sender: sender, Recipient: recipient, MessageBox: "q", Body: "x"})
	if strings.Contains(string(wire), "toll") {
		t.Fatalf("Message wire JSON has a toll field: %s", wire)
	}
	var in Message
	if err := json.Unmarshal([]byte(`{"sender":"a","body":"x","toll":{"txid":"zz"}}`), &in); err != nil {
		t.Fatal(err)
	}
	if again, _ := json.Marshal(&in); strings.Contains(string(again), "zz") {
		t.Fatalf("a toll field survived Message decode: %s", again)
	}
}
