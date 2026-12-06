package channels

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
)

func validStoredRecord(t *testing.T) *Record {
	t.Helper()
	payer := fixedKey(10)
	node := fixedKey(11)
	record := &Record{
		ChannelID: strings.Repeat("01", 32), PayerIdentityKey: payer.PubKey().ToDERHex(),
		PayerKey: payer.PubKey().ToDERHex(), NodeKey: node.PubKey().ToDERHex(),
		DepositTxID: strings.Repeat("02", 32), DepositValue: 1000, Fee: 10,
		RefundLockTime: 1000, State: StateOpened, CloseDueHeight: 900, OpenedAt: 1,
	}
	refund, _ := refundFor(record)
	digest, _ := SignatureHashFor(refund)
	sig, err := node.Sign(digest)
	if err != nil {
		t.Fatal(err)
	}
	der, _ := sig.ToDER()
	record.RefundSignature = lowerHexBytes(append(der, byte(SignatureHash)))
	return record
}

func lowerHexBytes(raw []byte) string { return fmtHex(raw) }

func fmtHex(raw []byte) string {
	const chars = "0123456789abcdef"
	out := make([]byte, len(raw)*2)
	for i, value := range raw {
		out[2*i], out[2*i+1] = chars[value>>4], chars[value&15]
	}
	return string(out)
}

func TestStorePersistsBeforeReturnAndReloads(t *testing.T) {
	dir := t.TempDir()
	store, err := OpenStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	record := validStoredRecord(t)
	if err := store.Insert(record); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "channels", record.ChannelID+".json")); err != nil {
		t.Fatalf("Insert returned before record existed: %v", err)
	}
	reloaded, err := OpenStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	got, ok := reloaded.Get(record.ChannelID)
	if !ok || got.RefundSignature != record.RefundSignature || got.DepositValue != record.DepositValue {
		t.Fatalf("record did not survive restart: %+v", got)
	}
	got.DepositValue = 1
	again, _ := reloaded.Get(record.ChannelID)
	if again.DepositValue != record.DepositValue {
		t.Fatal("Get exposed mutable store state")
	}
}

func TestStoreFailsClosedOnCorruption(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "channels")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, strings.Repeat("03", 32)+".json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenStore(filepath.Dir(dir)); err == nil {
		t.Fatal("corrupt channel state was ignored")
	}
}

func TestDurableRecordHasNoPrivateKeyField(t *testing.T) {
	typeOf := reflect.TypeOf(Record{})
	for i := 0; i < typeOf.NumField(); i++ {
		name := strings.ToLower(typeOf.Field(i).Name + " " + typeOf.Field(i).Tag.Get("json"))
		for _, forbidden := range []string{"private", "secret", "wif", "preimage"} {
			if strings.Contains(name, forbidden) {
				t.Fatalf("durable record exposes %q in field %s", forbidden, typeOf.Field(i).Name)
			}
		}
	}
}

func TestDeleteRetriesDirectorySyncAfterAmbiguousFailure(t *testing.T) {
	store, err := OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	record := validStoredRecord(t)
	if err := store.Insert(record); err != nil {
		t.Fatal(err)
	}
	fail := true
	store.syncFailure = func() error {
		if fail {
			fail = false
			return errors.New("injected sync failure")
		}
		return nil
	}
	if err := store.Delete(record.ChannelID); err == nil {
		t.Fatal("first delete did not report the sync failure")
	}
	if err := store.Delete(record.ChannelID); err != nil {
		t.Fatalf("retry delete: %v", err)
	}
	if _, exists := store.Get(record.ChannelID); exists {
		t.Fatal("retried durable delete remains in memory")
	}
}

func TestAdmissionSnapshotAllocationDoesNotScaleWithStoredBEEF(t *testing.T) {
	store := &Store{records: map[string]*Record{}}
	record := validStoredRecord(t)
	record.DepositBEEF = make([]byte, 1<<20)
	record.ConfirmationBEEF = make([]byte, 1<<20)
	store.records[record.ChannelID] = record

	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	for range 8 {
		got := store.admissionSnapshot()
		if len(got) != 1 || got[0].ChannelID != record.ChannelID {
			t.Fatalf("admission snapshot = %+v", got)
		}
		runtime.KeepAlive(got)
	}
	runtime.ReadMemStats(&after)
	if allocated := after.TotalAlloc - before.TotalAlloc; allocated >= 1<<20 {
		t.Fatalf("admission metadata scan allocated %d bytes for stored BEEF payloads", allocated)
	}
}

func TestStoreRejectsUnknownDuplicateAndTrailingJSON(t *testing.T) {
	for name, corrupt := range map[string]func([]byte, *Record) []byte{
		"unknown field": func(raw []byte, _ *Record) []byte {
			return append(append([]byte(nil), raw[:len(raw)-1]...), []byte(`,"unexpectedMoneyState":1}`)...)
		},
		"duplicate critical field": func(raw []byte, record *Record) []byte {
			prefix := []byte(`{"channelId":"` + record.ChannelID + `",`)
			return append(prefix, raw[1:]...)
		},
		"trailing object": func(raw []byte, _ *Record) []byte {
			return append(append([]byte(nil), raw...), []byte(` {}`)...)
		},
	} {
		t.Run(name, func(t *testing.T) {
			dataDir := t.TempDir()
			store, err := OpenStore(dataDir)
			if err != nil {
				t.Fatal(err)
			}
			record := validStoredRecord(t)
			if err := store.Insert(record); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(store.dir, record.ChannelID+".json")
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, corrupt(raw, record), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := OpenStore(dataDir); err == nil || !strings.Contains(err.Error(), "corrupt channel record") {
				t.Fatalf("corrupt record reload = %v", err)
			}
		})
	}
}
