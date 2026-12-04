package api

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/capbox"
	"github.com/BSVanon/Anvil/internal/messaging"
	"github.com/bsv-blockchain/go-sdk/message"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
)

func TestQueueAdminSuspendAndResume(t *testing.T) {
	q := newQueueRig(t, capbox.Options{}, nil)
	_, ownerHex, owner := newKeyWallet(t)
	id, secret := q.create(t, owner, nil)
	if a := q.send(t, id, secret, "kept-body-marker", nil); a.code != http.StatusOK {
		t.Fatal(a.code)
	}
	if a := q.admin(t, http.MethodPost, "/admin/boxes/suspend", `{"box":"`+id+`"}`); a.code != http.StatusOK {
		t.Fatalf("suspend = %d %s", a.code, a.body)
	}
	if a := q.send(t, id, secret, "x", nil); string(a.body) != queueRefusedBody {
		t.Fatalf("suspended send = %d %s", a.code, a.body)
	}
	list := q.admin(t, http.MethodGet, "/admin/boxes", "")
	var admin capbox.AdminList
	if err := json.Unmarshal(list.body, &admin); err != nil || len(admin.Boxes) != 1 || !admin.Boxes[0].Suspended || admin.Boxes[0].Owner != ownerHex {
		t.Fatalf("admin list = %d %s", list.code, list.body)
	}
	if bytes.Contains(list.body, []byte("kept-body-marker")) {
		t.Fatal("admin list carries message content")
	}
	// Suspending keeps stored messages.
	if stored, _ := q.srv.msgStore.List(ownerHex, capbox.DefaultMessageBox); len(stored) != 1 {
		t.Fatalf("stored after suspend = %d", len(stored))
	}
	if a := q.admin(t, http.MethodPost, "/admin/boxes/resume", `{"box":"`+id+`"}`); a.code != http.StatusOK {
		t.Fatalf("resume = %d %s", a.code, a.body)
	}
	if a := q.send(t, id, secret, "x", nil); a.code != http.StatusOK {
		t.Fatalf("resumed send = %d %s", a.code, a.body)
	}

	if a := q.admin(t, http.MethodPost, "/admin/boxes/suspend", `{"owner":"`+strings.ToUpper(ownerHex)+`"}`); a.code != http.StatusOK {
		t.Fatalf("suspend owner = %d %s", a.code, a.body)
	}
	if a := q.send(t, id, secret, "x", nil); string(a.body) != queueRefusedBody {
		t.Fatalf("owner-suspended send = %d %s", a.code, a.body)
	}
	out, code := authPost(t, owner, q.ts.URL+"/queues/create", map[string]any{})
	if code != http.StatusForbidden || out["code"] != "ERR_OWNER_SUSPENDED" {
		t.Fatalf("create while suspended = %d %v", code, out)
	}
	if a := q.admin(t, http.MethodPost, "/admin/boxes/resume", `{"owner":"`+ownerHex+`"}`); a.code != http.StatusOK {
		t.Fatalf("resume owner = %d %s", a.code, a.body)
	}

	for _, body := range []string{`{}`, `{"box":"` + id + `","owner":"` + ownerHex + `"}`, `{"box":"x","extra":1}`} {
		if a := q.admin(t, http.MethodPost, "/admin/boxes/suspend", body); a.code != http.StatusBadRequest {
			t.Fatalf("suspend %s = %d %s", body, a.code, a.body)
		}
	}
	if a := q.admin(t, http.MethodPost, "/admin/boxes/suspend", `{"box":"`+strings.Repeat("cd", capbox.IDBytes)+`"}`); a.code != http.StatusNotFound {
		t.Fatalf("suspend unknown = %d %s", a.code, a.body)
	}

	// Operator only: no token, and a BRC-31 identity that is not an operator.
	req, _ := http.NewRequest(http.MethodGet, q.ts.URL+"/admin/boxes", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("anonymous admin list = %d", resp.StatusCode)
	}
	if _, code := authPost(t, owner, q.ts.URL+"/admin/boxes/suspend", map[string]string{"box": id}); code != http.StatusForbidden {
		t.Fatalf("non-operator suspend = %d", code)
	}
}

func signedQueueHeaders(t *testing.T, key *ec.PrivateKey, id, body string, at time.Time) map[string]string {
	t.Helper()
	unix := strconv.FormatInt(at.Unix(), 10)
	sig, err := message.Sign(capbox.SignedPreimage(id, unix, []byte(body)), key, nil)
	if err != nil {
		t.Fatal(err)
	}
	return map[string]string{queueSignatureHeader: hex.EncodeToString(sig), queueTimeHeader: unix}
}

func TestQueueSecureFirstUseEndToEnd(t *testing.T) {
	q := newQueueRig(t, capbox.Options{}, nil)
	_, _, owner := newKeyWallet(t)
	id, secret := q.create(t, owner, map[string]any{"secure_first_use": true})
	first, _ := ec.NewPrivateKey()
	second, _ := ec.NewPrivateKey()
	now := q.clock.Now()

	q.send(t, id, secret, "unsigned", nil).codeIs(t, http.StatusForbidden, "ERR_SENDER_SIGNATURE_REQUIRED")
	q.send(t, id, secret, "junk", map[string]string{queueSignatureHeader: "zz", queueTimeHeader: "1"}).codeIs(t, http.StatusForbidden, "ERR_SENDER_SIGNATURE_REQUIRED")
	if a := q.send(t, id, secret, "one", signedQueueHeaders(t, first, id, "one", now)); a.code != http.StatusOK {
		t.Fatalf("first signed = %d %s", a.code, a.body)
	}
	q.send(t, id, secret, "two", signedQueueHeaders(t, second, id, "two", now)).codeIs(t, http.StatusForbidden, "ERR_SENDER_SIGNATURE_REQUIRED")
	if a := q.send(t, id, secret, "three", signedQueueHeaders(t, first, id, "three", now)); a.code != http.StatusOK {
		t.Fatalf("bound key again = %d %s", a.code, a.body)
	}
	if a := q.send(t, id, "wrong", "four", signedQueueHeaders(t, first, id, "four", now)); string(a.body) != queueRefusedBody {
		t.Fatalf("signed, wrong secret = %d %s", a.code, a.body)
	}

	out, code := authPost(t, owner, q.ts.URL+"/queues/list", nil)
	raw, _ := json.Marshal(out)
	keyHex := hex.EncodeToString(first.PubKey().Compressed())
	if code != http.StatusOK || bytes.Contains(raw, []byte(keyHex)) || !strings.Contains(string(raw), `"sender_bound":true`) {
		t.Fatalf("queues/list = %d %s", code, raw)
	}
	admin := q.admin(t, http.MethodGet, "/admin/boxes", "")
	if bytes.Contains(admin.body, []byte(keyHex)) {
		t.Fatal("admin list shows the bound key")
	}
}

func TestQueueCreateRules(t *testing.T) {
	t.Run("paid enabled and secure-first-use refused", func(t *testing.T) {
		q := newQueueRig(t, capbox.Options{}, nil)
		_, _, owner := newKeyWallet(t)
		out, code := authPost(t, owner, q.ts.URL+"/queues/create", map[string]any{"mode": "paid"})
		if code != http.StatusOK || out["secret"] != nil || out["queue"].(map[string]any)["mode"] != "paid" {
			t.Fatalf("paid create = %d %v", code, out)
		}
		out, code = authPost(t, owner, q.ts.URL+"/queues/create", map[string]any{"mode": "paid", "secure_first_use": true})
		if code != http.StatusBadRequest || out["code"] != "ERR_SECURE_FIRST_USE_PAID" {
			t.Fatalf("secure paid create = %d %v", code, out)
		}
		out, code = authPost(t, owner, q.ts.URL+"/queues/create", map[string]any{"rate_per_minute": 1_000_000})
		if code != http.StatusBadRequest || out["code"] != "ERR_INVALID_QUEUE_OPTION" {
			t.Fatalf("over-ceiling option = %d %v", code, out)
		}
		out, code = authPost(t, owner, q.ts.URL+"/queues/create", map[string]any{"unknown": true})
		if code != http.StatusBadRequest || out["code"] != "ERR_INVALID_QUEUE_OPTION" {
			t.Fatalf("unknown field = %d %v", code, out)
		}
	})
	t.Run("member rule", func(t *testing.T) {
		q := newQueueRig(t, capbox.Options{}, func(s *Server) { s.certificateGate.RequireSender = true })
		_, _, owner := newKeyWallet(t)
		out, code := authPost(t, owner, q.ts.URL+"/queues/create", map[string]any{})
		if code != http.StatusForbidden || out["code"] != "ERR_SENDER_CERTIFICATE_REQUIRED" {
			t.Fatalf("create without certificate = %d %v", code, out)
		}
	})
	t.Run("owner homed elsewhere", func(t *testing.T) {
		q := newQueueRig(t, capbox.Options{}, nil, func(*messaging.Store, string) MessagingPolicy {
			return MessagingPolicy{Home: stubHomeResolverAPI{state: messaging.Elsewhere}}
		})
		_, _, owner := newKeyWallet(t)
		out, code := authPost(t, owner, q.ts.URL+"/queues/create", map[string]any{})
		if code != http.StatusConflict || out["code"] != "ERR_OWNER_NOT_HOMED" {
			t.Fatalf("create while homed elsewhere = %d %v", code, out)
		}
	})
	t.Run("box limit", func(t *testing.T) {
		q := newQueueRig(t, capbox.Options{MaxBoxesPerOwner: 1}, nil)
		_, _, owner := newKeyWallet(t)
		q.create(t, owner, nil)
		out, code := authPost(t, owner, q.ts.URL+"/queues/create", map[string]any{})
		if code != http.StatusTooManyRequests || out["code"] != "ERR_QUEUE_LIMIT" {
			t.Fatalf("second create = %d %v", code, out)
		}
	})
	t.Run("owner routes need BRC-31", func(t *testing.T) {
		q := newQueueRig(t, capbox.Options{}, nil)
		req, _ := http.NewRequest(http.MethodPost, q.ts.URL+"/queues/create", strings.NewReader(`{}`))
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("anonymous create = %d", resp.StatusCode)
		}
		_, _, owner := newKeyWallet(t)
		_, _, stranger := newKeyWallet(t)
		id, _ := q.create(t, owner, nil)
		out, code := authPost(t, stranger, q.ts.URL+"/queues/rotate", map[string]any{"id": id})
		if code != http.StatusNotFound || out["code"] != "ERR_QUEUE_NOT_FOUND" {
			t.Fatalf("stranger rotate = %d %v", code, out)
		}
	})
}

func TestQueueOptionsRoute(t *testing.T) {
	q := newQueueRig(t, capbox.Options{}, nil)
	_, ownerHex, owner := newKeyWallet(t)
	id, secret := q.create(t, owner, nil)
	out, code := authPost(t, owner, q.ts.URL+"/queues/options", map[string]any{"id": id, "message_box": "jobs", "rate_per_minute": 5})
	queue, _ := out["queue"].(map[string]any)
	if code != http.StatusOK || queue["message_box"] != "jobs" || queue["rate_per_minute"] != float64(5) {
		t.Fatalf("options = %d %v", code, out)
	}
	if a := q.send(t, id, secret, "to jobs", nil); a.code != http.StatusOK {
		t.Fatal(a.code)
	}
	if stored, _ := q.srv.msgStore.List(ownerHex, "jobs"); len(stored) != 1 {
		t.Fatalf("jobs box holds %d", len(stored))
	}
	out, code = authPost(t, owner, q.ts.URL+"/queues/options", map[string]any{"id": id, "mode": "paid"})
	if code != http.StatusBadRequest || out["code"] != "ERR_INVALID_QUEUE_OPTION" {
		t.Fatalf("mode change = %d %v", code, out)
	}
}

func TestQueuePreflightAndDisabled(t *testing.T) {
	q := newQueueRig(t, capbox.Options{}, nil)
	req, _ := http.NewRequest(http.MethodOptions, q.ts.URL+"/q/"+strings.Repeat("ab", capbox.IDBytes), nil)
	req.Header.Set("Origin", "https://app.example")
	req.Header.Set("Access-Control-Request-Method", http.MethodPost)
	req.Header.Set("Access-Control-Request-Headers", "content-type, x-anvil-capability, x-anvil-sender-signature, x-anvil-sender-time")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent || resp.Header.Get("Access-Control-Allow-Origin") != "*" {
		t.Fatalf("preflight = %d %v", resp.StatusCode, resp.Header)
	}
	for _, h := range []string{"content-type", "x-anvil-capability", "x-anvil-sender-signature", "x-anvil-sender-time"} {
		if !headerHasToken(resp.Header.Get("Access-Control-Allow-Headers"), h) {
			t.Fatalf("preflight does not allow %s: %q", h, resp.Header.Get("Access-Control-Allow-Headers"))
		}
	}
	if !headerHasToken(resp.Header.Get("Access-Control-Allow-Methods"), http.MethodPost) {
		t.Fatalf("preflight methods = %q", resp.Header.Get("Access-Control-Allow-Methods"))
	}
	req, _ = http.NewRequest(http.MethodOptions, q.ts.URL+"/queues/create", nil)
	req.Header.Set("Access-Control-Request-Method", http.MethodPost)
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent || resp.Header.Get("Access-Control-Allow-Origin") != "*" {
		t.Fatalf("owner preflight = %d %v", resp.StatusCode, resp.Header)
	}

	q.srv.SetQueues(nil)
	q.send(t, strings.Repeat("ab", capbox.IDBytes), "s", "x", nil).codeIs(t, http.StatusNotFound, "ERR_QUEUES_DISABLED")
	_, _, owner := newKeyWallet(t)
	out, code := authPost(t, owner, q.ts.URL+"/queues/create", map[string]any{})
	if code != http.StatusNotFound || out["code"] != "ERR_QUEUES_DISABLED" {
		t.Fatalf("create while disabled = %d %v", code, out)
	}
	q.admin(t, http.MethodGet, "/admin/boxes", "").codeIs(t, http.StatusNotFound, "ERR_QUEUES_DISABLED")
}
