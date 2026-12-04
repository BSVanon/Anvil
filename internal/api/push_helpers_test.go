package api

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/rand"
	"encoding/base64"
	"io"
	"log"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/capbox"
	"github.com/BSVanon/Anvil/internal/netguard"
	"github.com/BSVanon/Anvil/internal/push"
)

// lockedLog is a log sink that any goroutine may write and the test may read.
type lockedLog struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *lockedLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *lockedLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

// capturePushLogs sends the slog default and the log package to one buffer for
// the test, so a leak through either shows in a scan.
func capturePushLogs(t *testing.T) *lockedLog {
	t.Helper()
	sink := &lockedLog{}
	prevSlog, prevOut, prevFlags := slog.Default(), log.Writer(), log.Flags()
	slog.SetDefault(slog.New(slog.NewTextHandler(sink, &slog.HandlerOptions{Level: slog.LevelDebug})))
	log.SetOutput(sink)
	t.Cleanup(func() {
		slog.SetDefault(prevSlog)
		log.SetOutput(prevOut)
		log.SetFlags(prevFlags)
	})
	return sink
}

// pushCapture is one push as the fake push service saw it.
type pushCapture struct {
	url    string
	header http.Header
	body   []byte
}

// fakePushService answers every push 201 and records it.
type fakePushService struct {
	mu     sync.Mutex
	got    []pushCapture
	status map[string]int
}

func newFakePushService(t *testing.T) *fakePushService {
	t.Helper()
	f := &fakePushService{status: map[string]int{}}
	netguard.SetRoundTripperForTest(t, f)
	return f
}

func (f *fakePushService) RoundTrip(req *http.Request) (*http.Response, error) {
	var body []byte
	if req.Body != nil {
		body, _ = io.ReadAll(req.Body)
		_ = req.Body.Close()
	}
	f.mu.Lock()
	f.got = append(f.got, pushCapture{url: req.URL.String(), header: req.Header.Clone(), body: body})
	status := http.StatusCreated
	if s, ok := f.status[req.URL.String()]; ok {
		status = s
	}
	f.mu.Unlock()
	return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(bytes.NewReader(nil)), Request: req}, nil
}

func (f *fakePushService) requests() []pushCapture {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]pushCapture(nil), f.got...)
}

func (f *fakePushService) await(t *testing.T, n int) []pushCapture {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if got := f.requests(); len(got) >= n {
			return got
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("fake push service saw %d requests, want %d", len(f.requests()), n)
	return nil
}

// pushRig is a queue rig with web push on, over a fake push service.
type pushRig struct {
	*queueRig
	hub   *push.Hub
	store *push.Store
	svc   *fakePushService
	logs  *lockedLog
}

func newPushRig(t *testing.T, window time.Duration, limits push.Limits) *pushRig {
	t.Helper()
	logs := capturePushLogs(t)
	svc := newFakePushService(t)
	q := newQueueRig(t, capbox.Options{}, nil)
	if limits.MaxPerOwner == 0 {
		limits.MaxPerOwner = 10
	}
	if limits.MaxTotal == 0 {
		limits.MaxTotal = 100
	}
	store, err := push.Open(t.TempDir(), limits)
	if err != nil {
		t.Fatal(err)
	}
	hub := push.NewHub(store, push.Options{Window: window, Subject: func() string { return "https://node.example.net" }})
	t.Cleanup(func() { _ = hub.Close() })
	q.srv.SetPush(hub)
	return &pushRig{queueRig: q, hub: hub, store: store, svc: svc, logs: logs}
}

// subscription is the browser's PushSubscription JSON for endpoint.
func subscription(t *testing.T, endpoint string) map[string]any {
	t.Helper()
	key, err := push.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	p256dh, err := push.EncodePublic(&key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	auth := make([]byte, 16)
	_, _ = rand.Read(auth)
	return map[string]any{
		"endpoint": endpoint,
		"keys":     map[string]any{"p256dh": p256dh, "auth": base64.RawURLEncoding.EncodeToString(auth)},
	}
}

// vapidPair makes an owner key pair as the app would.
func vapidPair(t *testing.T) (*ecdsa.PrivateKey, map[string]any) {
	t.Helper()
	key, err := push.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	priv, _ := push.EncodePrivate(key)
	pub, _ := push.EncodePublic(&key.PublicKey)
	return key, map[string]any{"privateKey": priv, "publicKey": pub}
}

// webDevice is a registerDevice body for a web device.
func webDevice(t *testing.T, device, endpoint string, scope map[string]any, vapid map[string]any) map[string]any {
	t.Helper()
	body := map[string]any{"deviceId": device, "platform": "web", "subscription": subscription(t, endpoint)}
	for k, v := range scope {
		body[k] = v
	}
	if vapid != nil {
		body["vapid"] = vapid
	}
	return body
}

func inboxScope() map[string]any { return map[string]any{"messageBox": "inbox"} }

func containsAny(haystack string, needles ...string) string {
	for _, n := range needles {
		if n != "" && strings.Contains(haystack, n) {
			return n
		}
	}
	return ""
}
