package api

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/capbox"
	"github.com/BSVanon/Anvil/internal/messaging"
	sdkwallet "github.com/bsv-blockchain/go-sdk/wallet"
)

type queueTestClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *queueTestClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *queueTestClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

func newQueueTestMsgStore(t *testing.T) *messaging.Store {
	t.Helper()
	store, err := messaging.NewStore(t.TempDir(), messaging.Options{TTLSeconds: 86400})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	return store
}

func newQueueTestStore(t *testing.T, opts capbox.Options) *capbox.Store {
	t.Helper()
	store, err := capbox.Open(t.TempDir(), opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	return store
}

// queueRig is a BRC-31 test server with capability queues on and a settable
// queue clock.
type queueRig struct {
	srv   *Server
	ts    *httptest.Server
	store *capbox.Store
	clock *queueTestClock
}

func newQueueRig(t *testing.T, opts capbox.Options, mutate func(*Server), policy ...func(*messaging.Store, string) MessagingPolicy) *queueRig {
	t.Helper()
	srv, _ := buildTestServerBRC31(t, nil, policy...)
	clock := &queueTestClock{now: time.Unix(1_800_000_000, 0)}
	if opts.Now == nil {
		opts.Now = clock.Now
	}
	store := newQueueTestStore(t, opts)
	srv.SetQueues(store)
	if mutate != nil {
		mutate(srv)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return &queueRig{srv: srv, ts: ts, store: store, clock: clock}
}

// create makes a queue over the BRC-31 owner route.
func (q *queueRig) create(t *testing.T, owner sdkwallet.Interface, opts map[string]any) (string, string) {
	t.Helper()
	if opts == nil {
		opts = map[string]any{}
	}
	out, code := authPost(t, owner, q.ts.URL+"/queues/create", opts)
	if code != http.StatusOK || out["status"] != "success" {
		t.Fatalf("create = %d %v", code, out)
	}
	queue, _ := out["queue"].(map[string]any)
	id, _ := queue["id"].(string)
	secret, _ := out["secret"].(string)
	wantSecret := true
	if mode, _ := opts["mode"].(string); mode == capbox.ModePaid {
		wantSecret = false
	}
	if id == "" || (wantSecret && secret == "") || (!wantSecret && secret != "") || queue["sender"] != capbox.SenderPrefix+id {
		t.Fatalf("create answer = %v", out)
	}
	return id, secret
}

type queueAnswer struct {
	code   int
	body   []byte
	header http.Header
}

// send POSTs a body to /q/{id} with the secret (when non-empty) and extra
// headers, as an anonymous sender.
func (q *queueRig) send(t *testing.T, id, secret, body string, extra map[string]string) queueAnswer {
	t.Helper()
	return sendQueueRequest(t, q.ts.URL, id, secret, body, extra)
}

func sendQueueRequest(t *testing.T, base, id, secret, body string, extra map[string]string) queueAnswer {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, base+"/q/"+id, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "text/plain")
	if secret != "" {
		req.Header.Set(queueSecretHeader, secret)
	}
	for k, v := range extra {
		req.Header.Set(k, v)
	}
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	resp.Header.Del("Date")
	return queueAnswer{code: resp.StatusCode, body: raw, header: resp.Header}
}

func (a queueAnswer) codeIs(t *testing.T, status int, code string) {
	t.Helper()
	if a.code != status || !strings.Contains(string(a.body), `"code":"`+code+`"`) {
		t.Fatalf("answer = %d %s, want %d %s", a.code, a.body, status, code)
	}
}

// adminQueueRequest calls an admin route with the operator token.
func (q *queueRig) admin(t *testing.T, method, path, body string) queueAnswer {
	t.Helper()
	req, err := http.NewRequest(method, q.ts.URL+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Anvil-Auth", "test-operator-token")
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return queueAnswer{code: resp.StatusCode, body: raw, header: resp.Header}
}
