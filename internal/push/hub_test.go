package push

import (
	"bytes"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/counters"
)

const testWindow = 300 * time.Millisecond

func TestArrivalsCoalesceToOnePushPerDevicePerWindow(t *testing.T) {
	svc := newFakeService(t)
	s := openTestStore(t, Limits{})
	h := newTestHub(t, s, testWindow, "https://node.example.net")
	for _, d := range []string{"one", "two"} {
		if err := s.Put(testSub(d, "https://push.example.net/"+d)); err != nil {
			t.Fatal(err)
		}
	}
	// N arrivals in a burst: the first wakes each device at once, the rest
	// share one push sent when the window ends.
	for i := 0; i < 25; i++ {
		h.MessageBoxArrival(testOwner, "inbox")
	}
	svc.await(t, 2)
	time.Sleep(testWindow / 3)
	if got := len(svc.requests()); got != 2 {
		t.Fatalf("pushes inside the window = %d, want 2 (one per device)", got)
	}
	got := svc.await(t, 4)
	time.Sleep(testWindow / 2)
	if got = svc.requests(); len(got) != 4 {
		t.Fatalf("pushes after the window = %d, want 4 (one more per device)", len(got))
	}
	// A quiet window passes: the next arrival wakes at once again.
	time.Sleep(testWindow)
	h.MessageBoxArrival(testOwner, "inbox")
	svc.await(t, 6)
}

func TestNoDeviceGetsTwoPushesWithinOneWindow(t *testing.T) {
	svc := newFakeService(t)
	s := openTestStore(t, Limits{})
	window := 150 * time.Millisecond
	h := newTestHub(t, s, window, "")
	if err := s.Put(testSub("one", "https://push.example.net/one")); err != nil {
		t.Fatal(err)
	}
	end := time.Now().Add(700 * time.Millisecond)
	for time.Now().Before(end) {
		h.MessageBoxArrival(testOwner, "inbox")
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(window + 50*time.Millisecond)
	got := svc.requests()
	if len(got) < 3 {
		t.Fatalf("pushes = %d, want at least 3 over 700ms", len(got))
	}
	for i := 1; i < len(got); i++ {
		// Timers fire a little early or late; a push inside half a window of
		// the last would be a second push for one window.
		if gap := got[i].at.Sub(got[i-1].at); gap < window*9/10 {
			t.Fatalf("pushes %d and %d are %s apart, inside one %s window", i-1, i, gap, window)
		}
	}
}

func TestCapturedPushHasNoSenderSizeOrContent(t *testing.T) {
	svc := newFakeService(t)
	s := openTestStore(t, Limits{})
	h := newTestHub(t, s, testWindow, "")
	if err := s.Put(testSub("one", "https://push.example.net/one")); err != nil {
		t.Fatal(err)
	}
	h.MessageBoxArrival(testOwner, "inbox")
	req := svc.await(t, 1)[0]
	if req.method != http.MethodPost || len(req.body) != 0 || req.url != "https://push.example.net/one" {
		t.Fatalf("push = %s %s body %d bytes", req.method, req.url, len(req.body))
	}
	allowed := map[string]bool{"Ttl": true, "Urgency": true, "Authorization": true}
	for name := range req.header {
		if !allowed[name] {
			t.Errorf("push carries an unexpected header %q", name)
		}
	}
	if req.header.Get("Urgency") != "normal" || req.header.Get("TTL") == "" {
		t.Fatalf("headers = %v", req.header)
	}
	// Nothing of the message (box, sender, size) appears anywhere in it.
	wire := fmt.Sprint(req.header, string(req.body), req.url)
	for _, leak := range []string{"inbox", testOwner, "sender", "size"} {
		if strings.Contains(wire, leak) {
			t.Errorf("push leaks %q", leak)
		}
	}
}

func TestFakeServiceVerifiesEachPushJWT(t *testing.T) {
	svc := newFakeService(t)
	s := openTestStore(t, Limits{})
	h := newTestHub(t, s, testWindow, "ops@node.example.net")
	ownerKey, ownerPriv, ownerPub := ownerKeyPair(t)
	own := testSub("owned", "https://push.example.net/owned")
	own.VAPIDPrivate, own.VAPIDPublic = ownerPriv, ownerPub
	if err := s.Put(own); err != nil {
		t.Fatal(err)
	}
	if err := s.Put(testSub("plain", "https://push.example.net/plain")); err != nil {
		t.Fatal(err)
	}
	h.MessageBoxArrival(testOwner, "inbox")
	reqs := svc.await(t, 2)
	for _, req := range reqs {
		token, k := bearer(t, req.header)
		want, pub := &s.nodeKey.PublicKey, s.NodePublicKey()
		if strings.HasSuffix(req.url, "/owned") {
			want, pub = &ownerKey.PublicKey, ownerPub
		}
		if k != pub {
			t.Fatalf("%s: k does not name the signing key", req.url)
		}
		aud, sub, exp, err := VerifyJWT(token, want)
		if err != nil {
			t.Fatalf("%s: %v", req.url, err)
		}
		if aud != "https://push.example.net" || sub != "mailto:ops@node.example.net" {
			t.Fatalf("%s: aud=%q sub=%q", req.url, aud, sub)
		}
		if ahead := time.Until(time.Unix(exp, 0)); ahead <= 0 || ahead > maxJWTLifetime {
			t.Fatalf("%s: exp is %s ahead, want within 12h", req.url, ahead)
		}
	}
	// The node's key does not verify the owner's subscription, and the
	// owner's key does not verify the plain one.
	for _, req := range reqs {
		token, _ := bearer(t, req.header)
		other := &ownerKey.PublicKey
		if strings.HasSuffix(req.url, "/owned") {
			other = &s.nodeKey.PublicKey
		}
		if _, _, _, err := VerifyJWT(token, other); err == nil {
			t.Fatalf("%s: verified under the wrong key", req.url)
		}
	}
}

func TestTwoNodesHoldingTheOwnerKeyBothPass(t *testing.T) {
	svc := newFakeService(t)
	ownerKey, ownerPriv, ownerPub := ownerKeyPair(t)
	nodes := make([]*Store, 2)
	for i := range nodes {
		nodes[i] = openTestStore(t, Limits{})
		sub := testSub("phone", "https://push.example.net/phone")
		sub.VAPIDPrivate, sub.VAPIDPublic = ownerPriv, ownerPub
		if err := nodes[i].Put(sub); err != nil {
			t.Fatal(err)
		}
		newTestHub(t, nodes[i], testWindow, "https://node"+fmt.Sprint(i)+".example.net").MessageBoxArrival(testOwner, "inbox")
	}
	reqs := svc.await(t, 2)
	subs := map[string]bool{}
	for _, req := range reqs {
		token, k := bearer(t, req.header)
		if k != ownerPub {
			t.Fatalf("a node did not sign with the owner key")
		}
		_, sub, _, err := VerifyJWT(token, &ownerKey.PublicKey)
		if err != nil {
			t.Fatal(err)
		}
		subs[sub] = true
	}
	if len(subs) != 2 {
		t.Fatalf("the two nodes' tokens differ only by their own sub claim, got %v", subs)
	}
	if nodes[0].NodePublicKey() == nodes[1].NodePublicKey() {
		t.Fatal("two nodes share a node key")
	}
}

func TestSubscriptionWithoutOwnerKeySignsWithTheNodeKey(t *testing.T) {
	svc := newFakeService(t)
	s := openTestStore(t, Limits{})
	h := newTestHub(t, s, testWindow, "")
	if err := s.Put(testSub("plain", "https://push.example.net/plain")); err != nil {
		t.Fatal(err)
	}
	h.MessageBoxArrival(testOwner, "inbox")
	token, k := bearer(t, svc.await(t, 1)[0].header)
	if k != s.NodePublicKey() {
		t.Fatal("k is not the node's public key")
	}
	if _, _, _, err := VerifyJWT(token, &s.nodeKey.PublicKey); err != nil {
		t.Fatal(err)
	}
}

func TestScopeSelectsTheSubscriptionsToWake(t *testing.T) {
	svc := newFakeService(t)
	s := openTestStore(t, Limits{})
	h := newTestHub(t, s, testWindow, "")
	box := testSub("box", "https://push.example.net/box")
	queue := testSub("queue", "https://push.example.net/queue")
	queue.Scope = Scope{Kind: ScopeQueue, Name: "q1"}
	for _, sub := range []Subscription{box, queue} {
		if err := s.Put(sub); err != nil {
			t.Fatal(err)
		}
	}
	h.MessageBoxArrival(testOwner, "elsewhere")
	h.MessageBoxArrival("02bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", "inbox")
	h.QueueArrival(testOwner, "q2")
	time.Sleep(50 * time.Millisecond)
	if got := len(svc.requests()); got != 0 {
		t.Fatalf("pushes for a box, owner or queue nobody registered = %d", got)
	}
	h.QueueArrival(testOwner, "q1")
	if got := svc.await(t, 1); !strings.HasSuffix(got[0].url, "/queue") {
		t.Fatalf("queue arrival woke %s", got[0].url)
	}
	h.MessageBoxArrival(testOwner, "inbox")
	svc.await(t, 2)
	if got := svc.requests(); !strings.HasSuffix(got[1].url, "/box") {
		t.Fatalf("box arrival woke %s", got[1].url)
	}
}

func TestPrivateEndpointRefusedAtRegistrationAndAtSend(t *testing.T) {
	s := openTestStore(t, Limits{})
	for _, endpoint := range []string{
		"https://127.0.0.1/x", "https://10.0.0.5/x", "https://192.168.1.1:8443/x", "https://[::1]/x",
		"https://169.254.169.254/latest", "https://localhost/x", "http://push.example.net/x",
		"https://user:pw@push.example.net/x", "ftp://push.example.net/x", "",
	} {
		if err := s.Put(testSub("d", endpoint)); err == nil {
			t.Errorf("registration accepted %q", endpoint)
		}
	}
	if s.Count() != 0 {
		t.Fatalf("a refused registration was stored")
	}

	// At send: a subscription that is stored anyway (an older file, a name
	// that later resolves to a private address) never reaches the network.
	// The real Public client refuses it at the dial, in the transport.
	before := counterTotal(t, "push_failed")
	s.mu.Lock()
	s.insertLocked(&Subscription{Owner: testOwner, DeviceID: "stored", Endpoint: "https://127.0.0.1:9/x",
		Scope: Scope{Kind: ScopeMessageBox, Name: "inbox"}}, 0, false)
	s.mu.Unlock()
	h := newTestHub(t, s, testWindow, "")
	h.MessageBoxArrival(testOwner, "inbox")
	deadline := time.Now().Add(2 * time.Second)
	for counterTotal(t, "push_failed") == before && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if counterTotal(t, "push_failed") == before {
		t.Fatal("a private endpoint was not refused at send")
	}
	if s.Count() != 1 {
		t.Fatal("a refused send dropped the subscription")
	}
}

func counterTotal(t *testing.T, name string) uint64 {
	t.Helper()
	fam, ok := counters.Default.Operator().Families[name]
	if !ok {
		t.Fatalf("no counter %q", name)
	}
	return fam.Total
}

func TestGoneAnswerDeletesTheSubscriptionAndItsKey(t *testing.T) {
	for _, status := range []int{http.StatusNotFound, http.StatusGone} {
		svc := newFakeService(t)
		s := openTestStore(t, Limits{})
		h := newTestHub(t, s, testWindow, "")
		_, priv, pub := ownerKeyPair(t)
		gone := testSub("gone", "https://push.example.net/gone")
		gone.VAPIDPrivate, gone.VAPIDPublic = priv, pub
		if err := s.Put(gone); err != nil {
			t.Fatal(err)
		}
		if err := s.Put(testSub("kept", "https://push.example.net/kept")); err != nil {
			t.Fatal(err)
		}
		svc.byURL["https://push.example.net/gone"] = status
		h.MessageBoxArrival(testOwner, "inbox")
		svc.await(t, 2)
		deadline := time.Now().Add(2 * time.Second)
		for s.Count() != 1 && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}
		if s.Count() != 1 || len(s.List(testOwner)) != 1 || s.List(testOwner)[0].DeviceID != "kept" {
			t.Fatalf("status %d: subscription not dropped", status)
		}
		if raw := readAllSubFiles(t, s); strings.Contains(raw, priv) {
			t.Fatalf("status %d: the owner key outlived its subscription", status)
		}
	}
}

func TestOtherFailuresKeepTheSubscription(t *testing.T) {
	for _, status := range []int{http.StatusBadRequest, http.StatusUnauthorized, http.StatusTooManyRequests, http.StatusInternalServerError, http.StatusMovedPermanently} {
		svc := newFakeService(t)
		svc.status = status
		svc.redirect = "https://other.example.net/elsewhere"
		s := openTestStore(t, Limits{})
		h := newTestHub(t, s, testWindow, "")
		if err := s.Put(testSub("one", "https://push.example.net/one")); err != nil {
			t.Fatal(err)
		}
		h.MessageBoxArrival(testOwner, "inbox")
		svc.await(t, 1)
		time.Sleep(50 * time.Millisecond)
		if s.Count() != 1 {
			t.Fatalf("status %d dropped the subscription", status)
		}
		for _, req := range svc.requests() {
			if strings.Contains(req.url, "other.example.net") {
				t.Fatalf("status %d: a redirect was followed", status)
			}
		}
	}
}

// lockedBuffer is a log sink the worker pool and the test may both touch.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestNoPrivateKeyReachesALogOrAPrint(t *testing.T) {
	var logs lockedBuffer
	svc := newFakeService(t)
	svc.status = http.StatusInternalServerError
	s := openTestStore(t, Limits{})
	h := NewHub(s, Options{
		Window: testWindow, Subject: func() string { return "" },
		Logger: slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
	})
	t.Cleanup(func() { _ = h.Close() })
	_, priv, pub := ownerKeyPair(t)
	sub := testSub("one", "https://push.example.net/secret-path")
	sub.VAPIDPrivate, sub.VAPIDPublic = priv, pub
	if err := s.Put(sub); err != nil {
		t.Fatal(err)
	}
	h.MessageBoxArrival(testOwner, "inbox")
	svc.await(t, 1)
	time.Sleep(50 * time.Millisecond)
	nodePriv, _ := EncodePrivate(s.nodeKey)
	got := s.Match(testOwner, Scope{Kind: ScopeMessageBox, Name: "inbox"})[0]
	printed := fmt.Sprintf("%v %+v %#v %s", got, got, got, got) + logs.String() + fmt.Sprint(s.List(testOwner))
	for _, secret := range []string{priv, nodePriv, "secret-path"} {
		if strings.Contains(printed, secret) {
			t.Fatalf("a secret reached a log or print: %q", secret[:6])
		}
	}
	if logs.String() == "" {
		t.Fatal("the failure was not logged at all")
	}
}
