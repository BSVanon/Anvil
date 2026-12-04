package messaging

import (
	"fmt"
	"testing"

	"github.com/BSVanon/Anvil/internal/envelope"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/syndtr/goleveldb/leveldb/util"
)

func TestBH1Cycle2AcknowledgementBatchStoresOneRoute(t *testing.T) {
	store, err := NewStore(t.TempDir(), Options{TTLSeconds: 3600})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	keys := make([]*ec.PrivateKey, 4)
	for i := range keys {
		keys[i] = privateHomeKey(t)
	}
	recipient := privateHomeKeyHex(keys[0])
	homes := []string{privateHomeKeyHex(keys[1]), privateHomeKeyHex(keys[2]), privateHomeKeyHex(keys[3])}
	entries := make([]string, 1000)
	for i := range entries {
		entries[i] = fmt.Sprintf("cycle2-route-%04d", i)
		copy := HomeMessageCopy{Message: Message{
			MessageID: entries[i], Sender: homes[0], Recipient: recipient,
			MessageBox: "inbox", Body: "opaque", Timestamp: int64(i + 1),
		}, AttestedBy: homes[0], EgressFloor: envelope.EgressPublicOK}
		if _, err := store.DeliverHomeMessageCopy(copy); err != nil {
			t.Fatal(err)
		}
	}
	_, entries, err = store.AcknowledgeEntries(recipient, entries, homes[1])
	if err != nil {
		t.Fatal(err)
	}
	if err := store.ProtectAcknowledgementEntries(recipient, entries, homes, envelope.EgressPublicOK, homes[1]); err != nil {
		t.Fatal(err)
	}
	iter := store.db.NewIterator(util.BytesPrefix(prefixAckHomes), nil)
	defer iter.Release()
	routes := 0
	for iter.Next() {
		routes++
	}
	if err := iter.Error(); err != nil {
		t.Fatal(err)
	}
	if routes != 1 {
		t.Fatalf("stored acknowledgement routes = %d, want 1", routes)
	}
}
