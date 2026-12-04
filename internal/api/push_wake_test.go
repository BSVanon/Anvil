package api

import (
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/messaging"
	"github.com/BSVanon/Anvil/internal/push"
)

func sendInbox(t *testing.T, r *pushRig, recipient, body string) {
	t.Helper()
	_, sender, _ := newKeyWallet(t)
	_, node, _ := newKeyWallet(t)
	if _, err := r.srv.msgStore.Send(&messaging.Message{Sender: sender, Recipient: recipient, MessageBox: "inbox", Body: body}, node); err != nil {
		t.Fatal(err)
	}
}

func TestPushWakesMessageBoxDeviceContentlessAndSignedWithOwnerKey(t *testing.T) {
	r := newPushRig(t, time.Hour, push.Limits{})
	_, ownerHex, owner := newKeyWallet(t)
	key, pair := vapidPair(t)
	if out, code := authPost(t, owner, r.ts.URL+"/registerDevice", webDevice(t, "phone", deviceEndpoint, inboxScope(), pair)); code != 200 {
		t.Fatalf("register: %d %v", code, out)
	}
	for i := 0; i < 5; i++ {
		sendInbox(t, r, ownerHex, "top-secret-body")
	}
	r.svc.await(t, 1)
	time.Sleep(150 * time.Millisecond)
	got := r.svc.requests()
	if len(got) != 1 {
		t.Fatalf("5 arrivals gave %d pushes in one window, want 1", len(got))
	}
	c := got[0]
	if c.url != deviceEndpoint || len(c.body) != 0 || c.header.Get("TTL") == "" {
		t.Fatalf("push = %s body %d ttl %q", c.url, len(c.body), c.header.Get("TTL"))
	}
	auth := c.header.Get("Authorization")
	rest, _ := strings.CutPrefix(auth, "vapid t=")
	token, k, _ := strings.Cut(rest, ", k=")
	if k != pair["publicKey"] {
		t.Fatal("the push was not signed with the owner's key")
	}
	aud, sub, exp, err := push.VerifyJWT(token, &key.PublicKey)
	if err != nil || aud != "https://push.example.net" || sub != "https://node.example.net" || exp-time.Now().Unix() > 12*3600 {
		t.Fatalf("jwt: %q %q %d %v", aud, sub, exp, err)
	}
	if strings.Contains(string(c.body)+auth+c.url, "top-secret-body") {
		t.Fatal("message content reached the push")
	}
	_, other, _ := newKeyWallet(t)
	sendInbox(t, r, other, "x")
	time.Sleep(100 * time.Millisecond)
	if len(r.svc.requests()) != 1 {
		t.Fatal("another recipient's message woke the device")
	}
}

func TestPushWakesQueueScopeDeviceOnAnonymousSend(t *testing.T) {
	r := newPushRig(t, time.Hour, push.Limits{})
	_, _, owner := newKeyWallet(t)
	id, secret := r.create(t, owner, nil)
	if out, code := authPost(t, owner, r.ts.URL+"/registerDevice", webDevice(t, "q", deviceEndpoint, map[string]any{"queue": id}, nil)); code != 200 {
		t.Fatalf("register: %d %v", code, out)
	}
	if a := r.send(t, id, secret, "queue-secret-body", nil); a.code >= 300 {
		t.Fatalf("send = %d %s", a.code, a.body)
	}
	got := r.svc.await(t, 1)
	if len(got[0].body) != 0 || strings.Contains(got[0].header.Get("Authorization")+got[0].url, "queue-secret-body") {
		t.Fatal("content reached the push")
	}
	if _, k, _ := strings.Cut(got[0].header.Get("Authorization"), ", k="); k != r.hub.NodePublicKey() {
		t.Fatal("a device without an owner key was not signed with the node key")
	}
	r.send(t, id, "wrong-secret", "x", nil)
	time.Sleep(100 * time.Millisecond)
	if len(r.svc.requests()) != 1 {
		t.Fatal("a refused send woke a device")
	}
}

func TestPushGoneEndpointDropsSubscriptionAndNoKeyReachesLogs(t *testing.T) {
	r := newPushRig(t, time.Hour, push.Limits{})
	_, ownerHex, owner := newKeyWallet(t)
	_, pair := vapidPair(t)
	r.svc.mu.Lock()
	r.svc.status[deviceEndpoint] = 410
	r.svc.mu.Unlock()
	if out, code := authPost(t, owner, r.ts.URL+"/registerDevice", webDevice(t, "phone", deviceEndpoint, inboxScope(), pair)); code != 200 {
		t.Fatalf("register: %d %v", code, out)
	}
	sendInbox(t, r, ownerHex, "body")
	r.svc.await(t, 1)
	deadline := time.Now().Add(2 * time.Second)
	for r.store.Count() != 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if r.store.Count() != 0 {
		t.Fatal("a 410 did not drop the subscription")
	}
	if leak := containsAny(r.logs.String(), pair["privateKey"].(string), "capability-token"); leak != "" {
		t.Fatalf("logs show %q", leak)
	}
}
