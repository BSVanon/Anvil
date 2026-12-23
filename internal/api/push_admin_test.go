package api

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/capbox"
	"github.com/BSVanon/Anvil/internal/push"
)

func pushAdminList(t *testing.T, r *pushRig) map[string]any {
	t.Helper()
	a := r.admin(t, http.MethodGet, "/admin/push", "")
	if a.code != http.StatusOK {
		t.Fatalf("GET /admin/push = %d %s", a.code, a.body)
	}
	var out map[string]any
	if err := json.Unmarshal(a.body, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// Row 413d: the operator lists every push device with an orphan flag and
// removes one device, or every orphan, without the owner.
func TestAdminPushListsAndRemovesOrphanDevices(t *testing.T) {
	r := newPushRig(t, 0, push.Limits{})
	_, _, owner := newKeyWallet(t)
	ownerKey := identityHex(t, owner)
	liveQueue, _ := r.create(t, owner, nil)
	deadQueue, _ := r.create(t, owner, nil)
	for device, scope := range map[string]map[string]any{
		"inbox": inboxScope(), "live": {"queue": liveQueue}, "dead": {"queue": deadQueue},
	} {
		if out, code := authPost(t, owner, r.ts.URL+"/registerDevice", webDevice(t, device, deviceEndpoint, scope, nil)); code != 200 {
			t.Fatalf("registerDevice %s = %d %v", device, code, out)
		}
	}
	if out, code := authPost(t, owner, r.ts.URL+"/queues/revoke", map[string]any{"id": deadQueue}); code != http.StatusOK {
		t.Fatalf("revoke = %d %v", code, out)
	}

	list := pushAdminList(t, r)
	if list["count"] != float64(3) || list["orphans"] != float64(1) {
		t.Fatalf("list = %v", list)
	}
	raw, _ := json.Marshal(list)
	if strings.Contains(string(raw), "capability-token") || strings.Contains(string(raw), "vapid") || strings.Contains(string(raw), "p256dh") {
		t.Fatalf("admin push list leaks an endpoint or key: %s", raw)
	}
	byDevice := map[string]map[string]any{}
	for _, item := range list["devices"].([]any) {
		device := item.(map[string]any)
		byDevice[device["deviceId"].(string)] = device
	}
	if byDevice["dead"]["orphan"] != true || byDevice["live"]["orphan"] != false || byDevice["inbox"]["orphan"] != false ||
		byDevice["dead"]["owner"] != ownerKey || byDevice["dead"]["endpointOrigin"] != "https://push.example.net" {
		t.Fatalf("devices = %v", byDevice)
	}

	// Arguments: exactly one form.
	for _, body := range []string{`{}`, `{"owner":"` + ownerKey + `"}`, `{"orphans":true,"owner":"` + ownerKey + `","deviceId":"live"}`, `{"orphans":false}`} {
		if a := r.admin(t, http.MethodPost, "/admin/push/remove", body); a.code != http.StatusBadRequest {
			t.Errorf("remove %s = %d, want 400", body, a.code)
		}
	}
	if a := r.admin(t, http.MethodPost, "/admin/push/remove", `{"owner":"`+ownerKey+`","deviceId":"nope"}`); a.code != http.StatusNotFound || !strings.Contains(string(a.body), "ERR_DEVICE_NOT_FOUND") {
		t.Fatalf("remove unknown = %d %s", a.code, a.body)
	}
	if a := r.admin(t, http.MethodPost, "/admin/push/remove", `{"orphans":true}`); a.code != http.StatusOK || !strings.Contains(string(a.body), `"removed":1`) {
		t.Fatalf("remove orphans = %d %s", a.code, a.body)
	}
	if got := r.store.List(ownerKey); len(got) != 2 {
		t.Fatalf("after removing orphans the owner holds %v", got)
	}
	if a := r.admin(t, http.MethodPost, "/admin/push/remove", `{"owner":"`+strings.ToUpper(ownerKey)+`","deviceId":"inbox"}`); a.code != http.StatusOK {
		t.Fatalf("remove one = %d %s", a.code, a.body)
	}
	if list := pushAdminList(t, r); list["count"] != float64(1) || list["orphans"] != float64(0) {
		t.Fatalf("list after removals = %v", list)
	}
}

func TestAdminPushIsOperatorOnlyAndNeedsPush(t *testing.T) {
	r := newPushRig(t, 0, push.Limits{})
	for _, call := range []struct{ method, path, body string }{
		{http.MethodGet, "/admin/push", ""}, {http.MethodPost, "/admin/push/remove", `{"orphans":true}`},
	} {
		req, _ := http.NewRequest(call.method, r.ts.URL+call.path, strings.NewReader(call.body))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized && resp.StatusCode != http.StatusForbidden {
			t.Errorf("%s %s without the operator token = %d", call.method, call.path, resp.StatusCode)
		}
	}
	off := newQueueRig(t, capbox.Options{}, nil)
	if a := off.admin(t, http.MethodGet, "/admin/push", ""); a.code != http.StatusNotFound || !strings.Contains(string(a.body), "ERR_PUSH_DISABLED") {
		t.Fatalf("push off = %d %s", a.code, a.body)
	}
}
