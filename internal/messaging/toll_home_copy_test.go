package messaging

import (
	"encoding/json"
	"strings"
	"testing"
)

func tollTestReceipt() *TollReceipt {
	return &TollReceipt{
		TxID: strings.Repeat("ab", 32), Vout: 2, Satoshis: 25,
		DerivationPrefix: "cHJlZml4", DerivationSuffix: "c3VmZml4", SenderIdentityKey: "02" + strings.Repeat("11", 32),
	}
}

// A toll message's named-home copy carries the receipt, the home it lands on
// stores and lists it, and an acknowledgement there finds it before deleting.
func TestHomeCopyCarriesTollReceiptAndAckFindsItFirst(t *testing.T) {
	home := testStore(t, Options{TTLSeconds: 3600})
	backup := testStore(t, Options{TTLSeconds: 3600})
	sender, owner := testIdentity(t), testIdentity(t)
	receipt := tollTestReceipt()
	msg := &Message{MessageID: "toll-copy-1", Sender: sender, Recipient: owner, MessageBox: "inbox", Body: "paid"}
	if _, err := home.SendWithToll(msg, testIdentity(t), receipt); err != nil {
		t.Fatal(err)
	}

	var paged []HomeMessageCopy
	if err := home.ForEachHomeMessagePage(owner, 4, func(c []HomeMessageCopy) error { paged = append(paged, c...); return nil }); err != nil {
		t.Fatal(err)
	}
	byID, ok, err := home.HomeMessageCopyByID(owner, msg.MessageID)
	if err != nil || !ok || len(paged) != 1 {
		t.Fatalf("copies: paged=%d byID ok=%v err=%v", len(paged), ok, err)
	}
	for name, copy := range map[string]HomeMessageCopy{"page": paged[0], "byID": byID} {
		wire, _ := json.Marshal(copy)
		var in HomeMessageCopy
		if err := json.Unmarshal(wire, &in); err != nil {
			t.Fatal(err)
		}
		if in.Toll == nil || *in.Toll != *receipt {
			t.Fatalf("%s copy receipt = %+v, want %+v", name, in.Toll, receipt)
		}
	}

	if _, err := backup.DeliverHomeMessageCopy(paged[0]); err != nil {
		t.Fatal(err)
	}
	listed, err := backup.List(owner, "inbox")
	if err != nil || len(listed) != 1 || listed[0].Toll == nil || *listed[0].Toll != *receipt {
		t.Fatalf("backup home list = %+v err=%v", listed, err)
	}
	// The acknowledgement at the backup home reads the message, receipt
	// included, before it deletes it; the receipt goes with the message.
	before, _ := backup.List(owner, "inbox")
	if n, _, err := backup.AcknowledgeEntries(owner, []string{msg.MessageID}, testIdentity(t)); err != nil || n != 1 {
		t.Fatalf("ack = %d %v", n, err)
	}
	if len(before) != 1 || before[0].Toll == nil || *before[0].Toll != *receipt {
		t.Fatalf("receipt not readable at the backup home before the ack: %+v", before)
	}
	if after, _ := backup.List(owner, "inbox"); len(after) != 0 {
		t.Fatalf("message survived the ack: %+v", after)
	}
}

// A copy's receipt that is not well formed is dropped; the message is kept.
func TestHomeCopyDropsMalformedTollReceipt(t *testing.T) {
	backup := testStore(t, Options{TTLSeconds: 3600})
	sender, owner := testIdentity(t), testIdentity(t)
	bad := tollTestReceipt()
	bad.TxID = strings.Repeat("z", 64)
	copy := HomeMessageCopy{Message: Message{MessageID: "toll-copy-2", Sender: sender, Recipient: owner,
		MessageBox: "inbox", Body: "x"}, AttestedBy: "sender", Toll: bad}
	if _, err := backup.DeliverHomeMessageCopy(copy); err != nil {
		t.Fatal(err)
	}
	listed, _ := backup.List(owner, "inbox")
	if len(listed) != 1 || listed[0].Toll != nil {
		t.Fatalf("malformed receipt stored: %+v", listed)
	}
}

// A message without a receipt has no toll field on its copy.
func TestHomeCopyOfPlainMessageHasNoTollField(t *testing.T) {
	home := testStore(t, Options{TTLSeconds: 3600})
	sender, owner := testIdentity(t), testIdentity(t)
	if _, err := home.Send(&Message{MessageID: "plain-1", Sender: sender, Recipient: owner, MessageBox: "inbox", Body: "x"}, testIdentity(t)); err != nil {
		t.Fatal(err)
	}
	copy, ok, err := home.HomeMessageCopyByID(owner, "plain-1")
	wire, _ := json.Marshal(copy)
	if err != nil || !ok || strings.Contains(string(wire), "toll") {
		t.Fatalf("plain copy = %s ok=%v err=%v", wire, ok, err)
	}
}
