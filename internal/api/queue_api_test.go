package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/capbox"
)

func TestQueueSendLandsInOwnerMessagebox(t *testing.T) {
	q := newQueueRig(t, capbox.Options{}, nil)
	_, ownerHex, owner := newKeyWallet(t)
	id, secret := q.create(t, owner, nil)

	answer := q.send(t, id, secret, "hello owner", nil)
	if answer.code != http.StatusOK {
		t.Fatalf("send = %d %s", answer.code, answer.body)
	}
	var receipt struct {
		Status    string `json:"status"`
		MessageID string `json:"messageId"`
	}
	if err := json.Unmarshal(answer.body, &receipt); err != nil || receipt.Status != "success" || receipt.MessageID == "" {
		t.Fatalf("receipt = %s", answer.body)
	}
	if answer.header.Get("Cache-Control") != "no-store" {
		t.Fatalf("send headers = %v", answer.header)
	}

	out, code := authPost(t, owner, q.ts.URL+"/listMessages", map[string]any{"messageBox": capbox.DefaultMessageBox})
	messages, _ := out["messages"].([]any)
	if code != http.StatusOK || len(messages) != 1 {
		t.Fatalf("listMessages = %d %v", code, out)
	}
	first := messages[0].(map[string]any)
	if first["sender"] != capbox.SenderPrefix+id || first["body"] != "hello owner" || first["messageId"] != receipt.MessageID {
		t.Fatalf("listed message = %v", first)
	}
	if stored, _ := q.srv.msgStore.List(ownerHex, capbox.DefaultMessageBox); len(stored) != 1 {
		t.Fatalf("store holds %d messages", len(stored))
	}

	out, code = authPost(t, owner, q.ts.URL+"/queues/list", map[string]any{})
	queues, _ := out["queues"].([]any)
	if code != http.StatusOK || len(queues) != 1 || queues[0].(map[string]any)["stored_messages"] != float64(1) {
		t.Fatalf("queues/list = %d %v", code, out)
	}

	out, code = authPost(t, owner, q.ts.URL+"/acknowledgeMessage", map[string]any{"messageIds": []string{receipt.MessageID}})
	if code != http.StatusOK {
		t.Fatalf("acknowledge = %d %v", code, out)
	}
	if stored, _ := q.srv.msgStore.List(ownerHex, capbox.DefaultMessageBox); len(stored) != 0 {
		t.Fatalf("store holds %d messages after acknowledge", len(stored))
	}
}

func TestQueueRefusalsAreByteIdentical(t *testing.T) {
	q := newQueueRig(t, capbox.Options{}, nil)
	_, _, owner := newKeyWallet(t)
	_, otherHex, other := newKeyWallet(t)
	live, liveSecret := q.create(t, owner, nil)
	revoked, revokedSecret := q.create(t, owner, nil)
	suspended, suspendedSecret := q.create(t, owner, nil)
	expiring, expiringSecret := q.create(t, owner, map[string]any{"expires_at": q.clock.Now().Unix() + 60})
	ownerSuspended, ownerSuspendedSecret := q.create(t, other, nil)

	if out, code := authPost(t, owner, q.ts.URL+"/queues/revoke", map[string]any{"id": revoked}); code != http.StatusOK {
		t.Fatalf("revoke = %d %v", code, out)
	}
	if a := q.admin(t, http.MethodPost, "/admin/boxes/suspend", `{"box":"`+suspended+`"}`); a.code != http.StatusOK {
		t.Fatalf("suspend box = %d %s", a.code, a.body)
	}
	if a := q.admin(t, http.MethodPost, "/admin/boxes/suspend", `{"owner":"`+otherHex+`"}`); a.code != http.StatusOK {
		t.Fatalf("suspend owner = %d %s", a.code, a.body)
	}
	q.clock.Advance(61 * time.Second)

	cases := map[string][2]string{
		"unknown":         {strings.Repeat("ab", capbox.IDBytes), liveSecret},
		"malformed":       {"not-a-queue", liveSecret},
		"uppercase":       {strings.ToUpper(live), liveSecret},
		"wrong secret":    {live, strings.Repeat("0", 2*capbox.SecretBytes)},
		"no secret":       {live, ""},
		"other's secret":  {live, revokedSecret},
		"revoked":         {revoked, revokedSecret},
		"suspended box":   {suspended, suspendedSecret},
		"suspended owner": {ownerSuspended, ownerSuspendedSecret},
		"expired":         {expiring, expiringSecret},
	}
	var reference *queueAnswer
	for name, c := range cases {
		a := q.send(t, c[0], c[1], "x", nil)
		if a.code != http.StatusNotFound || string(a.body) != queueRefusedBody {
			t.Fatalf("%s: %d %q", name, a.code, a.body)
		}
		if reference == nil {
			reference = &a
			continue
		}
		if !reflect.DeepEqual(a.header, reference.header) {
			t.Fatalf("%s: headers %v differ from %v", name, a.header, reference.header)
		}
	}
	if a := q.send(t, live, liveSecret, "x", nil); a.code != http.StatusOK {
		t.Fatalf("live queue = %d %s", a.code, a.body)
	}
}

func TestQueueOldSecretWorksOnlyInsideTheGraceWindow(t *testing.T) {
	q := newQueueRig(t, capbox.Options{}, nil)
	_, _, owner := newKeyWallet(t)
	id, oldSecret := q.create(t, owner, nil)
	out, code := authPost(t, owner, q.ts.URL+"/queues/rotate", map[string]any{"id": id})
	newSecret, _ := out["secret"].(string)
	if code != http.StatusOK || newSecret == "" || newSecret == oldSecret {
		t.Fatalf("rotate = %d %v", code, out)
	}
	if out["previous_secret_valid_until"] != float64(q.clock.Now().Unix()+600) {
		t.Fatalf("grace end = %v", out["previous_secret_valid_until"])
	}
	q.clock.Advance(599 * time.Second)
	if a := q.send(t, id, oldSecret, "x", nil); a.code != http.StatusOK {
		t.Fatalf("old secret inside the window = %d %s", a.code, a.body)
	}
	q.clock.Advance(time.Second)
	if a := q.send(t, id, oldSecret, "x", nil); a.code != http.StatusNotFound || string(a.body) != queueRefusedBody {
		t.Fatalf("old secret after the window = %d %s", a.code, a.body)
	}
	if a := q.send(t, id, newSecret, "x", nil); a.code != http.StatusOK {
		t.Fatalf("new secret = %d %s", a.code, a.body)
	}
}

func TestQueueLimitRefusalsRevealNoOtherQueue(t *testing.T) {
	t.Run("rate", func(t *testing.T) {
		q := newQueueRig(t, capbox.Options{BoxRatePerMinute: 1}, nil)
		_, ownerHex, owner := newKeyWallet(t)
		a, aSecret := q.create(t, owner, nil)
		b, bSecret := q.create(t, owner, nil)
		if r := q.send(t, a, aSecret, "x", nil); r.code != http.StatusOK {
			t.Fatalf("first = %d %s", r.code, r.body)
		}
		limited := q.send(t, a, aSecret, "x", nil)
		limited.codeIs(t, http.StatusTooManyRequests, "ERR_RATE_LIMITED")
		if limited.header.Get("Retry-After") == "" {
			t.Fatal("no Retry-After")
		}
		if r := q.send(t, a, "wrong", "x", nil); string(r.body) != queueRefusedBody {
			t.Fatalf("wrong secret on a limited queue = %d %s", r.code, r.body)
		}
		if r := q.send(t, b, bSecret, "x", nil); r.code != http.StatusOK {
			t.Fatalf("other queue = %d %s", r.code, r.body)
		}
		for _, leak := range []string{a, b, ownerHex} {
			if bytes.Contains(limited.body, []byte(leak)) {
				t.Fatalf("rate refusal names %s", leak)
			}
		}
	})
	t.Run("quota", func(t *testing.T) {
		q := newQueueRig(t, capbox.Options{BoxMaxMessages: 1}, nil)
		_, ownerHex, owner := newKeyWallet(t)
		a, aSecret := q.create(t, owner, nil)
		b, bSecret := q.create(t, owner, nil)
		if r := q.send(t, a, aSecret, "x", nil); r.code != http.StatusOK {
			t.Fatalf("first = %d %s", r.code, r.body)
		}
		full := q.send(t, a, aSecret, "x", nil)
		full.codeIs(t, http.StatusTooManyRequests, "ERR_QUEUE_FULL")
		if r := q.send(t, a, "wrong", "x", nil); string(r.body) != queueRefusedBody {
			t.Fatalf("wrong secret on a full queue = %d %s", r.code, r.body)
		}
		if r := q.send(t, b, bSecret, "x", nil); r.code != http.StatusOK {
			t.Fatalf("other queue = %d %s", r.code, r.body)
		}
		for _, leak := range []string{a, b, ownerHex} {
			if bytes.Contains(full.body, []byte(leak)) {
				t.Fatalf("quota refusal names %s", leak)
			}
		}
	})
}

func TestQueueBodyRules(t *testing.T) {
	q := newQueueRig(t, capbox.Options{}, nil)
	_, _, owner := newKeyWallet(t)
	id, secret := q.create(t, owner, nil)
	q.send(t, id, secret, "", nil).codeIs(t, http.StatusBadRequest, "ERR_INVALID_MESSAGE_BODY")
	q.send(t, id, secret, "\xff\xfe", nil).codeIs(t, http.StatusBadRequest, "ERR_INVALID_MESSAGE_BODY")
	q.send(t, id, secret, strings.Repeat("a", capbox.MaxBodyBytes+1), nil).codeIs(t, http.StatusRequestEntityTooLarge, "ERR_MESSAGE_BODY_TOO_LARGE")
	if a := q.send(t, id, secret, strings.Repeat("a", capbox.MaxBodyBytes), nil); a.code != http.StatusOK {
		t.Fatalf("1 MiB body = %d %s", a.code, a.body)
	}
}
