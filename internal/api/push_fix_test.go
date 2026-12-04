package api

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/push"
)

func TestDeviceRoutesAnswerTheCORSPreflight(t *testing.T) {
	r := newPushRig(t, 0, push.Limits{})
	for _, route := range []struct{ method, path string }{
		{"POST", "/registerDevice"}, {"POST", "/unregisterDevice"}, {"GET", "/devices"},
	} {
		req, err := http.NewRequest(http.MethodOptions, r.ts.URL+route.path, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Origin", "https://app.example.net")
		req.Header.Set("Access-Control-Request-Method", route.method)
		req.Header.Set("Access-Control-Request-Headers", "content-type,x-bsv-auth-version")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusNoContent || resp.Header.Get("Access-Control-Allow-Origin") == "" ||
			!strings.Contains(resp.Header.Get("Access-Control-Allow-Methods"), route.method) {
			t.Errorf("preflight %s %s = %d, allow-origin %q, allow-methods %q", route.method, route.path,
				resp.StatusCode, resp.Header.Get("Access-Control-Allow-Origin"), resp.Header.Get("Access-Control-Allow-Methods"))
		}
	}
}

func TestRegisterDevicePlatformAndSchemeRefusals(t *testing.T) {
	r := newPushRig(t, 0, push.Limits{})
	_, _, owner := newKeyWallet(t)
	cases := []struct {
		name   string
		body   map[string]any
		status int
		code   string
	}{
		{"web without a subscription", map[string]any{"deviceId": "d", "platform": "web", "messageBox": "inbox"}, 400, "ERR_INVALID_DEVICE"},
		{"web with fcmToken and no subscription", map[string]any{"deviceId": "d", "platform": "web", "fcmToken": "t", "messageBox": "inbox"}, 400, "ERR_INVALID_DEVICE"},
		{"other platform without fcmToken", map[string]any{"deviceId": "d", "platform": "ios"}, 400, "ERR_PLATFORM_UNSUPPORTED"},
		{"other platform with fcmToken", map[string]any{"deviceId": "d", "platform": "android", "fcmToken": "t"}, 400, "ERR_PLATFORM_UNSUPPORTED"},
		{"wss endpoint", webDevice(t, "d", "wss://push.example.net/x", inboxScope(), nil), 400, "ERR_PUSH_ENDPOINT_REFUSED"},
	}
	for _, c := range cases {
		out, code := authPost(t, owner, r.ts.URL+"/registerDevice", c.body)
		if code != c.status || out["code"] != c.code {
			t.Errorf("%s: %d %v, want %d %s", c.name, code, out, c.status, c.code)
		}
	}
	if r.store.Count() != 0 {
		t.Fatal("a refused registration was stored")
	}
}

func TestRegisterDeviceStoresOwnerKeysCanonicalAndPushesSendThem(t *testing.T) {
	r := newPushRig(t, time.Hour, push.Limits{})
	_, ownerHex, owner := newKeyWallet(t)
	key, pair := vapidPair(t)
	padded := map[string]any{
		"privateKey": " " + pair["privateKey"].(string) + "=\n",
		"publicKey":  pair["publicKey"].(string) + "=",
	}
	if out, code := authPost(t, owner, r.ts.URL+"/registerDevice", webDevice(t, "phone", deviceEndpoint, inboxScope(), padded)); code != 200 {
		t.Fatalf("register: %d %v", code, out)
	}
	sendInbox(t, r, ownerHex, "body")
	c := r.svc.await(t, 1)[0]
	rest, _ := strings.CutPrefix(c.header.Get("Authorization"), "vapid t=")
	token, k, _ := strings.Cut(rest, ", k=")
	if k != pair["publicKey"] {
		t.Fatalf("k= is %q, want the canonical unpadded key", k)
	}
	if _, _, _, err := push.VerifyJWT(token, &key.PublicKey); err != nil {
		t.Fatalf("jwt does not verify against the owner's key: %v", err)
	}
}

// A burst gets one push at once and one more at the window's end, none after.
func TestPushBurstGetsOnePushAtOnceAndOneAtTheWindowEnd(t *testing.T) {
	window := 400 * time.Millisecond
	r := newPushRig(t, window, push.Limits{})
	_, ownerHex, owner := newKeyWallet(t)
	if out, code := authPost(t, owner, r.ts.URL+"/registerDevice", webDevice(t, "phone", deviceEndpoint, inboxScope(), nil)); code != 200 {
		t.Fatalf("register: %d %v", code, out)
	}
	start := time.Now()
	for i := 0; i < 5; i++ {
		sendInbox(t, r, ownerHex, "body")
	}
	r.svc.await(t, 1)
	time.Sleep(window / 4)
	if n := len(r.svc.requests()); n != 1 || time.Since(start) >= window {
		t.Fatalf("pushes inside the window = %d after %s, want exactly 1", n, time.Since(start))
	}
	r.svc.await(t, 2)
	time.Sleep(window * 3 / 2)
	if n := len(r.svc.requests()); n != 2 {
		t.Fatalf("pushes after the window = %d, want 2 (one at once, one at the end)", n)
	}
}
