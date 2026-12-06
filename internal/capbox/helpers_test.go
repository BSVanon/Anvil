package capbox

import (
	"encoding/hex"
	"path/filepath"
	"sync"
	"testing"
	"time"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/syndtr/goleveldb/leveldb"
)

type testClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *testClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

type delivered struct {
	Recipient, MessageBox, Sender string
	Body                          []byte
	Toll                          *TollReceipt
}

// fakeSink is an in-memory messagebox with per-pair usage counters.
type fakeSink struct {
	mu       sync.Mutex
	messages []delivered
	usage    map[string][2]int64
	fullErr  error
}

func newFakeSink() *fakeSink { return &fakeSink{usage: map[string][2]int64{}} }

func (f *fakeSink) Deliver(recipient, messageBox, sender string, body []byte, toll *TollReceipt) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fullErr != nil {
		return "", f.fullErr
	}
	f.messages = append(f.messages, delivered{recipient, messageBox, sender, append([]byte(nil), body...), toll})
	u := f.usage[sender+"|"+recipient]
	f.usage[sender+"|"+recipient] = [2]int64{u[0] + 1, u[1] + int64(len(body))}
	return "msg-" + time.Now().Format("150405.000000000"), nil
}

func (f *fakeSink) Usage(sender, recipient string) (int64, int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	u := f.usage[sender+"|"+recipient]
	return u[0], u[1], nil
}

// clear drops what sender holds in recipient's boxes (acknowledge or TTL).
func (f *fakeSink) clear(sender, recipient string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.usage, sender+"|"+recipient)
}

func (f *fakeSink) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.messages)
}

type harness struct {
	store *Store
	sink  *fakeSink
	clock *testClock
	path  string
}

func newHarness(t *testing.T, opts Options) *harness {
	t.Helper()
	clock := &testClock{t: time.Unix(1_800_000_000, 0)}
	opts.Now = clock.Now
	path := filepath.Join(t.TempDir(), "capbox")
	store, err := Open(path, opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	sink := newFakeSink()
	store.SetSink(sink)
	return &harness{store: store, sink: sink, clock: clock, path: path}
}

func testOwner(t *testing.T) string {
	t.Helper()
	key, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(key.PubKey().Compressed())
}

func (h *harness) create(t *testing.T, owner string, opts QueueOptions) (QueueView, string) {
	t.Helper()
	view, secret, err := h.store.Create(owner, opts)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	return view, secret
}

func (h *harness) send(id, secret, body string) error {
	_, err := h.store.Send(SendRequest{ID: id, Secret: secret, Body: []byte(body)})
	return err
}

// dumpDB returns every key and value of the store's database.
func (h *harness) dumpDB(t *testing.T) [][2][]byte {
	t.Helper()
	return dumpLevelDB(t, h.store.db)
}

func dumpLevelDB(t *testing.T, db *leveldb.DB) [][2][]byte {
	t.Helper()
	iter := db.NewIterator(nil, nil)
	defer iter.Release()
	var out [][2][]byte
	for iter.Next() {
		out = append(out, [2][]byte{append([]byte(nil), iter.Key()...), append([]byte(nil), iter.Value()...)})
	}
	if err := iter.Error(); err != nil {
		t.Fatal(err)
	}
	return out
}

func ptr[T any](v T) *T { return &v }
