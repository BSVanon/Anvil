package messaging

import (
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/syndtr/goleveldb/leveldb"
)

func TestCommitBatchRetryKeepsHeldTimestampForForward(t *testing.T) {
	s := slotStore(t, Options{})
	now := time.Unix(1_700_000_000, 0)
	s.now = func() time.Time { return now }
	recipient := testIdentity(t)
	first := batchCopies(testIdentity(t), []string{recipient}, "retry-timestamp")
	if stored, err := s.CommitBatch(first, ""); err != nil || !stored[0] {
		t.Fatalf("first commit = %v, %v", stored, err)
	}
	originalTimestamp := first[0].Message.Timestamp
	now = now.Add(5 * time.Second)
	retry := batchCopies(first[0].Message.Sender, []string{recipient}, "retry-timestamp")
	if stored, err := s.CommitBatch(retry, ""); err != nil || stored[0] {
		t.Fatalf("retry commit = %v, %v", stored, err)
	}
	if retry[0].Message.Timestamp != originalTimestamp {
		t.Fatalf("retry timestamp = %d, want held timestamp %d", retry[0].Message.Timestamp, originalTimestamp)
	}
}

func slotStore(t *testing.T, opts Options) *Store {
	t.Helper()
	s, err := NewStore(t.TempDir(), opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func slotMsg(sender, recipient, id, body string, ts int64) *Message {
	return &Message{MessageID: id, Sender: sender, Recipient: recipient, MessageBox: "b", Body: body, Timestamp: ts}
}

func TestSlotKeepsOriginsApart(t *testing.T) {
	s := slotStore(t, Options{})
	alice := testIdentity(t)
	originA, originM := testIdentity(t), testIdentity(t)

	// M claims Alice as the sender with the same ID: a different origin is a
	// different slot, so both messages are stored, in either arrival order.
	for _, order := range [][2]string{{originA, originM}, {originM, originA}} {
		recipient := testIdentity(t)
		for i, origin := range order {
			ok, err := s.Deliver(slotMsg(alice, recipient, "same", "from "+origin[:6], 100+int64(i)), origin)
			if err != nil || !ok {
				t.Fatalf("Deliver from %s = %v, %v", origin[:6], ok, err)
			}
		}
		got, err := s.List(recipient, "b")
		if err != nil || len(got) != 2 {
			t.Fatalf("List = %d messages, %v; both origins must be listed", len(got), err)
		}
		// Acknowledging by ID removes every message with it in this inbox.
		if n, err := s.Acknowledge(recipient, []string{"same"}); err != nil || n != 2 {
			t.Fatalf("Acknowledge = %d, %v", n, err)
		}
		if got, _ := s.List(recipient, "b"); len(got) != 0 {
			t.Fatalf("%d messages left after acknowledge", len(got))
		}
	}

	// The same slot twice is still one message.
	recipient := testIdentity(t)
	if ok, _ := s.Deliver(slotMsg(alice, recipient, "x", "one", 1), originA); !ok {
		t.Fatal("first copy not stored")
	}
	if ok, err := s.Deliver(slotMsg(alice, recipient, "x", "one", 1), originA); ok || err != nil {
		t.Fatalf("same slot again = %v, %v; want an idempotent drop", ok, err)
	}
}

func TestAcknowledgementBlocksOnlyTheAcknowledgedCopy(t *testing.T) {
	s := slotStore(t, Options{})
	alice, recipient, origin := testIdentity(t), testIdentity(t), testIdentity(t)

	if ok, _ := s.Deliver(slotMsg(alice, recipient, "id", "first", 100), origin); !ok {
		t.Fatal("not stored")
	}
	if n, err := s.Acknowledge(recipient, []string{"id"}); err != nil || n != 1 {
		t.Fatalf("Acknowledge = %d, %v", n, err)
	}
	// A replay of the acknowledged forward (same timestamp) is dropped.
	if ok, err := s.Deliver(slotMsg(alice, recipient, "id", "first", 100), origin); ok || err != nil {
		t.Fatalf("replay = %v, %v; want dropped", ok, err)
	}
	// A fresh forward with the same slot and a new timestamp is stored.
	if ok, err := s.Deliver(slotMsg(alice, recipient, "id", "second", 200), origin); !ok || err != nil {
		t.Fatalf("fresh forward = %v, %v; want stored", ok, err)
	}
	if _, err := s.Acknowledge(recipient, []string{"id"}); err != nil {
		t.Fatal(err)
	}
	// A local send of the acknowledged ID is accepted, as canon accepts it.
	local := slotMsg(alice, recipient, "id", "third", 0)
	if id, err := s.Send(local, ""); err != nil || id != "id" {
		t.Fatalf("local resend = %q, %v", id, err)
	}
	// An ID acknowledged before it arrived blocks a copy signed before the
	// acknowledgement, not one signed after.
	other := testIdentity(t)
	if _, err := s.Acknowledge(other, []string{"early"}); err != nil {
		t.Fatal(err)
	}
	if ok, _ := s.Deliver(slotMsg(alice, other, "early", "old", 1), origin); ok {
		t.Fatal("a copy signed before the acknowledgement must be dropped")
	}
	if ok, _ := s.Deliver(slotMsg(alice, other, "early", "new", s.now().Unix()+60), origin); !ok {
		t.Fatal("a copy signed after the acknowledgement must be stored")
	}
}

func TestLegacyRecordStaysListableAckableAndHoldsItsSlot(t *testing.T) {
	s := slotStore(t, Options{})
	alice, recipient := testIdentity(t), testIdentity(t)
	origin := testIdentity(t)

	// A record from before slots: primary, (recipient, id) pointer, expiry.
	legacy := &StoredMessage{Message: *slotMsg(alice, recipient, "old", "legacy", 5), AttestedBy: origin, ReceivedAt: s.now().Unix()}
	seedLegacyRecord(t, s, legacy)

	if got, err := s.List(recipient, "b"); err != nil || len(got) != 1 {
		t.Fatalf("legacy List = %d, %v", len(got), err)
	}
	// Its own slot is taken; another origin's message with the same ID is not blocked.
	if ok, _ := s.Deliver(slotMsg(alice, recipient, "old", "again", 5), origin); ok {
		t.Fatal("the legacy record's own slot must read as taken")
	}
	if ok, err := s.Deliver(slotMsg(alice, recipient, "old", "other", 6), testIdentity(t)); !ok || err != nil {
		t.Fatalf("another origin = %v, %v; want stored", ok, err)
	}
	if n, err := s.Acknowledge(recipient, []string{"old"}); err != nil || n != 2 {
		t.Fatalf("Acknowledge = %d, %v; want both", n, err)
	}
	checkCounterInvariant(t, s)
}

func seedLegacyRecord(t *testing.T, s *Store, record *StoredMessage) {
	t.Helper()
	data, err := encodeRecord(record)
	if err != nil {
		t.Fatal(err)
	}
	primary := primaryKey(record.Recipient, record.MessageBox, 1)
	value := counter{Count: 1, Bytes: int64(len(record.Body))}
	batch := new(leveldb.Batch)
	batch.Put(primary, data)
	batch.Put(indexKey(record.Recipient, record.MessageID), primary)
	batch.Put(expiryKey(record.ReceivedAt, primary), nil)
	for _, key := range [][]byte{pairCounterKey(record.Sender, record.Recipient), inboxCounterKey(record.Recipient), keyNodeCounter} {
		if err := putCounter(batch, key, value); err != nil {
			t.Fatal(err)
		}
	}
	putUint64(batch, keyMetaSeq, 1)
	if err := s.db.Write(batch, nil); err != nil {
		t.Fatal(err)
	}
	s.seq = 1
}

func batchCopies(sender string, recipients []string, id string) []BatchCopy {
	copies := make([]BatchCopy, len(recipients))
	for i, r := range recipients {
		copies[i] = BatchCopy{Message: *slotMsg(sender, r, id, "batch", 0), Store: true}
	}
	return copies
}

func TestCommitBatchIsAllOrNone(t *testing.T) {
	s := slotStore(t, Options{MaxInboxMessages: 1})
	sender := testIdentity(t)
	recipients := []string{testIdentity(t), testIdentity(t), testIdentity(t)}

	// Fill the middle recipient's inbox.
	if _, err := s.Send(&Message{Sender: testIdentity(t), Recipient: recipients[1], MessageBox: "b", Body: "x"}, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CommitBatch(batchCopies(sender, recipients, "bid"), ""); !errors.Is(err, ErrInboxQuota) {
		t.Fatalf("CommitBatch = %v, want ErrInboxQuota", err)
	}
	for _, r := range []string{recipients[0], recipients[2]} {
		if got, _ := s.List(r, "b"); len(got) != 0 {
			t.Fatalf("a refused batch stored a copy for %s", r[:6])
		}
	}
	checkCounterInvariant(t, s)

	// Once the space frees, the same batch delivers to all, and a retry of
	// the delivered batch is an identical resend: success, one copy each.
	filler, _ := s.List(recipients[1], "b")
	for _, m := range filler {
		if _, err := s.Acknowledge(recipients[1], []string{m.MessageID}); err != nil {
			t.Fatal(err)
		}
	}
	stored, err := s.CommitBatch(batchCopies(sender, recipients, "bid"), "")
	if err != nil || len(stored) != 3 || !stored[0] || !stored[1] || !stored[2] {
		t.Fatalf("CommitBatch = %v, %v", stored, err)
	}
	stored, err = s.CommitBatch(batchCopies(sender, recipients, "bid"), "")
	if err != nil || stored[0] || stored[1] || stored[2] {
		t.Fatalf("retry = %v, %v; want success with nothing newly stored", stored, err)
	}
	for _, r := range recipients {
		if got, _ := s.List(r, "b"); len(got) != 1 {
			t.Fatalf("%s holds %d copies, want 1", r[:6], len(got))
		}
	}
	// The same slot with a different message is a duplicate.
	changed := batchCopies(sender, recipients[:1], "bid")
	changed[0].Message.Body = "different"
	if _, err := s.CommitBatch(changed, ""); !errors.Is(err, ErrDuplicateMessage) {
		t.Fatalf("changed body = %v, want ErrDuplicateMessage", err)
	}
}

func TestCommitBatchTwoIdenticalBatchesAtOnce(t *testing.T) {
	s := slotStore(t, Options{})
	sender := testIdentity(t)
	recipients := []string{testIdentity(t), testIdentity(t), testIdentity(t)}
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := s.CommitBatch(batchCopies(sender, recipients, "race"), ""); err != nil {
				t.Errorf("CommitBatch: %v", err)
			}
		}()
	}
	wg.Wait()
	for _, r := range recipients {
		if got, _ := s.List(r, "b"); len(got) != 1 {
			t.Fatalf("%s holds %d copies, want exactly 1", r[:6], len(got))
		}
	}
	checkCounterInvariant(t, s)
}
