package capbox

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestCreateMakesRandomSecretStoredOnlyAsHash(t *testing.T) {
	h := newHarness(t, Options{})
	owner := testOwner(t)
	view, secret := h.create(t, owner, QueueOptions{})
	if len(view.ID) != 2*IDBytes || !validID(view.ID) {
		t.Fatalf("id %q is not %d random bytes in hex", view.ID, IDBytes)
	}
	if len(secret) != 2*SecretBytes {
		t.Fatalf("secret has %d hex chars, want %d", len(secret), 2*SecretBytes)
	}
	_, other := h.create(t, owner, QueueOptions{})
	if other == secret {
		t.Fatal("two creates returned the same secret")
	}
	if view.Sender != "queue:"+view.ID || view.Mode != ModeCapability || view.Kind != KindQueue {
		t.Fatalf("view = %+v", view)
	}
	foundHash := false
	for _, kv := range h.dumpDB(t) {
		if bytes.Contains(kv[0], []byte(secret)) || bytes.Contains(kv[1], []byte(secret)) {
			t.Fatalf("plaintext secret stored under %q", kv[0])
		}
		if bytes.Contains(kv[1], []byte(hashHex(secret))) {
			foundHash = true
		}
	}
	if !foundHash {
		t.Fatal("SHA-256 of the secret not stored")
	}
	raw, _ := json.Marshal(view)
	if bytes.Contains(raw, []byte(hashHex(secret))) || bytes.Contains(raw, []byte(secret)) {
		t.Fatal("owner view carries the secret or its hash")
	}
}

func TestValidSendLandsInOwnerMessagebox(t *testing.T) {
	h := newHarness(t, Options{})
	owner := testOwner(t)
	view, secret := h.create(t, owner, QueueOptions{MessageBox: ptr("inbox-a")})
	receipt, err := h.store.Send(SendRequest{ID: view.ID, Secret: secret, Body: []byte("opaque text")})
	if err != nil || receipt.MessageID == "" {
		t.Fatalf("send = %+v, %v", receipt, err)
	}
	if h.sink.count() != 1 {
		t.Fatalf("delivered %d", h.sink.count())
	}
	got := h.sink.messages[0]
	if got.Recipient != owner || got.MessageBox != "inbox-a" || got.Sender != "queue:"+view.ID || string(got.Body) != "opaque text" {
		t.Fatalf("delivered %+v", got)
	}
}

func TestBodyRules(t *testing.T) {
	h := newHarness(t, Options{})
	view, secret := h.create(t, testOwner(t), QueueOptions{})
	if err := h.send(view.ID, secret, ""); !errors.Is(err, ErrBodyInvalid) {
		t.Fatalf("empty body: %v", err)
	}
	if _, err := h.store.Send(SendRequest{ID: view.ID, Secret: secret, Body: []byte{0xff, 0xfe}}); !errors.Is(err, ErrBodyInvalid) {
		t.Fatalf("non-UTF-8 body: %v", err)
	}
	if err := h.send(view.ID, secret, strings.Repeat("a", MaxBodyBytes+1)); !errors.Is(err, ErrBodyTooLarge) {
		t.Fatalf("oversize body: %v", err)
	}
	if err := h.send(view.ID, secret, strings.Repeat("a", MaxBodyBytes)); err != nil {
		t.Fatalf("1 MiB body: %v", err)
	}
}

func TestEveryRefusalIsIdentical(t *testing.T) {
	h := newHarness(t, Options{})
	owner := testOwner(t)
	live, liveSecret := h.create(t, owner, QueueOptions{})
	revoked, revokedSecret := h.create(t, owner, QueueOptions{})
	if err := h.store.Revoke(owner, revoked.ID); err != nil {
		t.Fatal(err)
	}
	expiring, expiringSecret := h.create(t, owner, QueueOptions{ExpiresAt: ptr(h.clock.Now().Unix() + 60)})
	suspended, suspendedSecret := h.create(t, owner, QueueOptions{})
	if err := h.store.SuspendBox(suspended.ID); err != nil {
		t.Fatal(err)
	}
	otherOwner := testOwner(t)
	ownerSusp, ownerSuspSecret := h.create(t, otherOwner, QueueOptions{})
	if err := h.store.SuspendOwner(otherOwner); err != nil {
		t.Fatal(err)
	}
	// A paid record can only exist if a later release writes one; this
	// release refuses sends to it like any other.
	paid := &record{ID: strings.Repeat("ab", IDBytes), Kind: KindQueue, Owner: owner, Mode: ModePaid,
		Secrets: []secretEntry{{Hash: hashHex("paid-secret")}}, RatePerMinute: 10, MaxMessages: 10, MaxBytes: 1000}
	if err := h.store.putRecord(paid); err != nil {
		t.Fatal(err)
	}
	h.clock.Advance(2 * time.Minute)

	cases := map[string][2]string{
		"unknown":         {strings.Repeat("cd", IDBytes), liveSecret},
		"malformed":       {"not-an-id", liveSecret},
		"uppercase":       {strings.ToUpper(live.ID), liveSecret},
		"empty":           {"", ""},
		"wrong secret":    {live.ID, revokedSecret},
		"no secret":       {live.ID, ""},
		"revoked":         {revoked.ID, revokedSecret},
		"expired":         {expiring.ID, expiringSecret},
		"suspended box":   {suspended.ID, suspendedSecret},
		"suspended owner": {ownerSusp.ID, ownerSuspSecret},
		"paid":            {paid.ID, "paid-secret"},
	}
	for name, c := range cases {
		if err := h.send(c[0], c[1], "x"); err != ErrRefused {
			t.Errorf("%s: got %v, want ErrRefused", name, err)
		}
	}
	if h.sink.count() != 0 {
		t.Fatalf("a refused send was delivered")
	}
	if err := h.send(live.ID, liveSecret, "x"); err != nil {
		t.Fatalf("live send: %v", err)
	}
}

func TestOldSecretWorksOnlyInsideGraceWindow(t *testing.T) {
	h := newHarness(t, Options{RotationGrace: 600 * time.Second})
	owner := testOwner(t)
	view, oldSecret := h.create(t, owner, QueueOptions{})
	newSecret, validUntil, err := h.store.Rotate(owner, view.ID)
	if err != nil {
		t.Fatal(err)
	}
	if validUntil != h.clock.Now().Unix()+600 {
		t.Fatalf("validUntil = %d", validUntil)
	}
	if err := h.send(view.ID, oldSecret, "a"); err != nil {
		t.Fatalf("old secret inside grace: %v", err)
	}
	if err := h.send(view.ID, newSecret, "b"); err != nil {
		t.Fatalf("new secret: %v", err)
	}
	h.clock.Advance(599 * time.Second)
	if err := h.send(view.ID, oldSecret, "c"); err != nil {
		t.Fatalf("old secret at 599s: %v", err)
	}
	h.clock.Advance(time.Second)
	if err := h.send(view.ID, oldSecret, "d"); err != ErrRefused {
		t.Fatalf("old secret after grace: %v", err)
	}
	if err := h.send(view.ID, newSecret, "e"); err != nil {
		t.Fatalf("new secret after grace: %v", err)
	}
}

func TestRevokeAndExpiry(t *testing.T) {
	h := newHarness(t, Options{})
	owner := testOwner(t)
	view, secret := h.create(t, owner, QueueOptions{})
	if err := h.store.Revoke(owner, view.ID); err != nil {
		t.Fatal(err)
	}
	if err := h.send(view.ID, secret, "x"); err != ErrRefused {
		t.Fatalf("revoked send: %v", err)
	}
	if _, _, err := h.store.Rotate(owner, view.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("rotate revoked: %v", err)
	}
	if err := h.store.Revoke(testOwner(t), view.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("revoke by another owner: %v", err)
	}
	if _, _, err := h.store.Create(owner, QueueOptions{ExpiresAt: ptr(h.clock.Now().Unix())}); !errors.Is(err, ErrInvalidOption) {
		t.Fatalf("expiry in the past: %v", err)
	}
}

func TestPaidModeEnabledAndSecureFirstUseRefusedOnPaid(t *testing.T) {
	h := newHarness(t, Options{})
	owner := testOwner(t)
	paidView, secret, err := h.store.Create(owner, QueueOptions{Mode: ptr(ModePaid)})
	if err != nil || paidView.Mode != ModePaid || secret != "" {
		t.Fatalf("paid create: view=%+v secret=%q err=%v", paidView, secret, err)
	}
	if _, _, err := h.store.Rotate(owner, paidView.ID); !errors.Is(err, ErrInvalidOption) {
		t.Fatalf("paid rotate: %v", err)
	}
	if _, _, err := h.store.Create(owner, QueueOptions{Mode: ptr("other")}); !errors.Is(err, ErrInvalidOption) {
		t.Fatalf("unknown mode: %v", err)
	}
	paid := &record{Kind: KindQueue, Owner: owner, Mode: ModePaid}
	if err := h.store.applyOptions(paid, QueueOptions{SecureFirstUse: ptr(true)}, h.clock.Now().Unix()); !errors.Is(err, ErrSecureFirstUsePay) {
		t.Fatalf("secure-on-first-use on paid: %v", err)
	}
	view, _ := h.create(t, owner, QueueOptions{})
	if _, err := h.store.Update(owner, view.ID, QueueOptions{Mode: ptr(ModeCapability)}); !errors.Is(err, ErrInvalidOption) {
		t.Fatalf("mode change: %v", err)
	}
}

func TestOptionsRespectNodeCeilings(t *testing.T) {
	h := newHarness(t, Options{BoxRatePerMinute: 10, BoxMaxMessages: 20, BoxMaxBytes: 1000})
	owner := testOwner(t)
	for name, opts := range map[string]QueueOptions{
		"rate":        {RatePerMinute: ptr(11)},
		"zero rate":   {RatePerMinute: ptr(0)},
		"messages":    {MaxMessages: ptr(21)},
		"bytes":       {MaxBytes: ptr(int64(1001))},
		"empty box":   {MessageBox: ptr("")},
		"control":     {MessageBox: ptr("a\nb")},
		"long box":    {MessageBox: ptr(strings.Repeat("b", MaxMessageBoxBytes+1))},
		"past expiry": {ExpiresAt: ptr(int64(1))},
	} {
		if _, _, err := h.store.Create(owner, opts); !errors.Is(err, ErrInvalidOption) {
			t.Errorf("%s: %v", name, err)
		}
	}
	view, _ := h.create(t, owner, QueueOptions{RatePerMinute: ptr(5), MaxMessages: ptr(7), MaxBytes: ptr(int64(500))})
	if view.RatePerMinute != 5 || view.MaxMessages != 7 || view.MaxBytes != 500 || view.MessageBox != DefaultMessageBox {
		t.Fatalf("view = %+v", view)
	}
	updated, err := h.store.Update(owner, view.ID, QueueOptions{MaxMessages: ptr(9)})
	if err != nil || updated.MaxMessages != 9 || updated.RatePerMinute != 5 {
		t.Fatalf("update = %+v, %v", updated, err)
	}
	list, err := h.store.List(owner)
	if err != nil || len(list) != 1 || list[0].MaxMessages != 9 {
		t.Fatalf("list = %+v, %v", list, err)
	}
	if list, err := h.store.List(testOwner(t)); err != nil || len(list) != 0 {
		t.Fatalf("another owner's list = %+v, %v", list, err)
	}
}

func TestSchemaVersionGuard(t *testing.T) {
	h := newHarness(t, Options{})
	if err := h.store.db.Put([]byte(keyVersion), []byte("2"), nil); err != nil {
		t.Fatal(err)
	}
	if err := h.store.Close(); err != nil {
		t.Fatal(err)
	}
	if s, err := Open(h.path, Options{}); err == nil {
		_ = s.Close()
		t.Fatal("opened a store with a newer schema")
	}
}
