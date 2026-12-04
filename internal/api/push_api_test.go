package api

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/push"
)

const deviceEndpoint = "https://push.example.net/wpush/v2/capability-token"

func TestRegisterDeviceAnswersCanonShapeAndListShowsNoSecrets(t *testing.T) {
	r := newPushRig(t, 0, push.Limits{})
	_, _, owner := newKeyWallet(t)
	_, pair := vapidPair(t)

	out, code := authPost(t, owner, r.ts.URL+"/registerDevice", webDevice(t, "phone", deviceEndpoint, inboxScope(), pair))
	if code != http.StatusOK || out["status"] != "success" || out["deviceId"] != "phone" || out["message"] == "" {
		t.Fatalf("registerDevice = %d %v", code, out)
	}
	list, code, _ := authGet(t, owner, r.ts.URL+"/devices")
	devices, _ := list["devices"].([]any)
	if code != http.StatusOK || list["status"] != "success" || len(devices) != 1 {
		t.Fatalf("devices = %d %v", code, list)
	}
	device := devices[0].(map[string]any)
	if device["deviceId"] != "phone" || device["platform"] != "web" || device["endpointOrigin"] != "https://push.example.net" {
		t.Fatalf("device = %v", device)
	}
	scope, _ := device["scope"].(map[string]any)
	if scope["kind"] != "messageBox" || scope["name"] != "inbox" || device["createdAt"] == nil || device["lastUsed"] == nil {
		t.Fatalf("device = %v", device)
	}
	raw, _ := json.Marshal(list)
	if leak := containsAny(string(raw), "capability-token", "p256dh", "privateKey", pair["privateKey"].(string)); leak != "" {
		t.Fatalf("the device list shows %q", leak)
	}
}

func TestRegisterDeviceRefusals(t *testing.T) {
	r := newPushRig(t, 0, push.Limits{})
	_, _, owner := newKeyWallet(t)
	mismatched := func() map[string]any {
		_, a := vapidPair(t)
		_, b := vapidPair(t)
		return map[string]any{"privateKey": a["privateKey"], "publicKey": b["publicKey"]}
	}
	badKeys := webDevice(t, "d", deviceEndpoint, inboxScope(), nil)
	badKeys["subscription"].(map[string]any)["keys"] = map[string]any{"p256dh": "AAAA", "auth": "AAAA"}
	otherPlatform := map[string]any{"deviceId": "d", "platform": "ios", "fcmToken": "token"}
	both := webDevice(t, "d", deviceEndpoint, map[string]any{"messageBox": "inbox", "queue": "q"}, nil)
	neither := webDevice(t, "d", deviceEndpoint, nil, nil)
	noSubscription := map[string]any{"deviceId": "d", "platform": "web", "messageBox": "inbox"}
	withFCM := webDevice(t, "d", deviceEndpoint, inboxScope(), nil)
	withFCM["fcmToken"] = "token"

	cases := []struct {
		name   string
		body   map[string]any
		status int
		code   string
	}{
		{"mismatched VAPID pair", webDevice(t, "d", deviceEndpoint, inboxScope(), mismatched()), 400, "ERR_VAPID_KEY_MISMATCH"},
		{"half a VAPID pair", webDevice(t, "d", deviceEndpoint, inboxScope(), map[string]any{"privateKey": "x", "publicKey": ""}), 400, "ERR_VAPID_KEY_MISMATCH"},
		{"other platform", otherPlatform, 400, "ERR_PLATFORM_UNSUPPORTED"},
		{"private endpoint", webDevice(t, "d", "https://10.1.2.3/x", inboxScope(), nil), 400, "ERR_PUSH_ENDPOINT_REFUSED"},
		{"loopback endpoint", webDevice(t, "d", "https://127.0.0.1:8443/x", inboxScope(), nil), 400, "ERR_PUSH_ENDPOINT_REFUSED"},
		{"plain http endpoint", webDevice(t, "d", "http://push.example.net/x", inboxScope(), nil), 400, "ERR_PUSH_ENDPOINT_REFUSED"},
		{"endpoint with credentials", webDevice(t, "d", "https://u:p@push.example.net/x", inboxScope(), nil), 400, "ERR_PUSH_ENDPOINT_REFUSED"},
		{"both scopes", both, 400, "ERR_INVALID_DEVICE"},
		{"no scope", neither, 400, "ERR_INVALID_DEVICE"},
		{"no subscription", noSubscription, 400, "ERR_INVALID_DEVICE"},
		{"malformed subscription keys", badKeys, 400, "ERR_INVALID_DEVICE"},
		{"fcmToken on a web device", withFCM, 400, "ERR_INVALID_DEVICE"},
		{"unknown field", map[string]any{"deviceId": "d", "platform": "web", "surprise": 1}, 400, "ERR_INVALID_DEVICE"},
		{"empty device id", webDevice(t, "", deviceEndpoint, inboxScope(), nil), 400, "ERR_INVALID_DEVICE"},
		{"queue the owner does not hold", webDevice(t, "d", deviceEndpoint, map[string]any{"queue": "00000000000000000000000000000000"}, nil), 404, "ERR_QUEUE_NOT_FOUND"},
	}
	for _, c := range cases {
		out, code := authPost(t, owner, r.ts.URL+"/registerDevice", c.body)
		if code != c.status || out["code"] != c.code {
			t.Errorf("%s: %d %v, want %d %s", c.name, code, out, c.status, c.code)
		}
	}
	if r.store.Count() != 0 {
		t.Fatalf("a refused registration was stored: %d", r.store.Count())
	}
}

func TestRegisterDeviceQueueScopeNeedsOwnQueue(t *testing.T) {
	r := newPushRig(t, 0, push.Limits{})
	_, _, owner := newKeyWallet(t)
	_, _, stranger := newKeyWallet(t)
	id, _ := r.create(t, owner, nil)
	if out, code := authPost(t, stranger, r.ts.URL+"/registerDevice", webDevice(t, "d", deviceEndpoint, map[string]any{"queue": id}, nil)); code != 404 || out["code"] != "ERR_QUEUE_NOT_FOUND" {
		t.Fatalf("another identity's queue: %d %v", code, out)
	}
	if out, code := authPost(t, owner, r.ts.URL+"/registerDevice", webDevice(t, "d", deviceEndpoint, map[string]any{"queue": id}, nil)); code != 200 {
		t.Fatalf("own queue: %d %v", code, out)
	}
	if out, code := authPost(t, owner, r.ts.URL+"/queues/revoke", map[string]any{"id": id}); code != 200 {
		t.Fatalf("revoke: %d %v", code, out)
	}
	if out, code := authPost(t, owner, r.ts.URL+"/registerDevice", webDevice(t, "e", deviceEndpoint, map[string]any{"queue": id}, nil)); code != 404 {
		t.Fatalf("revoked queue: %d %v", code, out)
	}
}

func TestDeviceLimitsAnswerCodedRefusals(t *testing.T) {
	r := newPushRig(t, 0, push.Limits{MaxPerOwner: 2, MaxTotal: 3})
	_, _, a := newKeyWallet(t)
	_, _, b := newKeyWallet(t)
	reg := func(w interface{}, device string) (map[string]any, int) {
		wallet := a
		if w == "b" {
			wallet = b
		}
		return authPost(t, wallet, r.ts.URL+"/registerDevice", webDevice(t, device, deviceEndpoint, inboxScope(), nil))
	}
	for _, d := range []string{"1", "2"} {
		if out, code := reg("a", d); code != 200 {
			t.Fatalf("device %s: %d %v", d, code, out)
		}
	}
	if out, code := reg("a", "3"); code != 429 || out["code"] != "ERR_DEVICE_LIMIT" {
		t.Fatalf("third device: %d %v", code, out)
	}
	if out, code := reg("a", "2"); code != 200 {
		t.Fatalf("re-registering a held device: %d %v", code, out)
	}
	if out, code := reg("b", "x"); code != 200 {
		t.Fatalf("other identity: %d %v", code, out)
	}
	if out, code := reg("b", "y"); code != 429 || out["code"] != "ERR_PUSH_STORE_FULL" {
		t.Fatalf("node cap: %d %v", code, out)
	}
}

func TestUnregisterDeviceDeletesSubscriptionAndKey(t *testing.T) {
	r := newPushRig(t, 0, push.Limits{})
	_, _, owner := newKeyWallet(t)
	_, _, other := newKeyWallet(t)
	_, pair := vapidPair(t)
	if out, code := authPost(t, owner, r.ts.URL+"/registerDevice", webDevice(t, "phone", deviceEndpoint, inboxScope(), pair)); code != 200 {
		t.Fatalf("register: %d %v", code, out)
	}
	// Another identity can't see or delete it.
	if out, code := authPost(t, other, r.ts.URL+"/unregisterDevice", map[string]any{"deviceId": "phone"}); code != 404 || out["code"] != "ERR_DEVICE_NOT_FOUND" {
		t.Fatalf("another identity's unregister: %d %v", code, out)
	}
	if list, _, _ := authGet(t, other, r.ts.URL+"/devices"); len(list["devices"].([]any)) != 0 {
		t.Fatalf("another identity lists %v", list)
	}
	if r.store.Count() != 1 {
		t.Fatal("another identity deleted the device")
	}
	out, code := authPost(t, owner, r.ts.URL+"/unregisterDevice", map[string]any{"deviceId": "phone"})
	if code != 200 || out["status"] != "success" || out["deviceId"] != "phone" {
		t.Fatalf("unregister: %d %v", code, out)
	}
	if r.store.Count() != 0 {
		t.Fatal("the subscription survived its unregister")
	}
	if out, code := authPost(t, owner, r.ts.URL+"/unregisterDevice", map[string]any{"deviceId": "phone"}); code != 404 {
		t.Fatalf("second unregister: %d %v", code, out)
	}
}

func TestPushRoutesNeedBRC31AndAnswerDisabled(t *testing.T) {
	r := newPushRig(t, 0, push.Limits{})
	for _, path := range []string{"/registerDevice", "/unregisterDevice"} {
		resp, err := http.Post(r.ts.URL+path, "application/json", strings.NewReader(`{}`))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("unauthenticated POST %s = %d", path, resp.StatusCode)
		}
	}
	resp, err := http.Get(r.ts.URL + "/devices")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("unauthenticated GET /devices = %d", resp.StatusCode)
	}

	r.srv.SetPush(nil)
	_, _, owner := newKeyWallet(t)
	if out, code := authPost(t, owner, r.ts.URL+"/registerDevice", webDevice(t, "d", deviceEndpoint, inboxScope(), nil)); code != 404 || out["code"] != "ERR_PUSH_DISABLED" {
		t.Fatalf("disabled register: %d %v", code, out)
	}
	if out, code, _ := authGet(t, owner, r.ts.URL+"/devices"); code != 404 || out["code"] != "ERR_PUSH_DISABLED" {
		t.Fatalf("disabled list: %d %v", code, out)
	}
}
