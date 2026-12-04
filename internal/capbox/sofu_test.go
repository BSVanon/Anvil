package capbox

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/message"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
)

func signedSend(t *testing.T, key *ec.PrivateKey, id, secret, body string, at time.Time) SendRequest {
	t.Helper()
	unix := strconv.FormatInt(at.Unix(), 10)
	sig, err := message.Sign(SignedPreimage(id, unix, []byte(body)), key, nil)
	if err != nil {
		t.Fatal(err)
	}
	return SendRequest{ID: id, Secret: secret, Body: []byte(body), Signature: sig, Time: unix}
}

func recomputableBindingHash(id string, compressedKey []byte) string {
	h := sha256.New()
	_, _ = h.Write([]byte(boundHashDomain + id + "\n"))
	_, _ = h.Write(compressedKey)
	return hex.EncodeToString(h.Sum(nil))
}

func TestSecureFirstUseBindsAndEnforces(t *testing.T) {
	h := newHarness(t, Options{})
	owner := testOwner(t)
	view, secret := h.create(t, owner, QueueOptions{SecureFirstUse: ptr(true)})
	if !view.SecureFirstUse || view.SenderBound {
		t.Fatalf("view = %+v", view)
	}
	first, _ := ec.NewPrivateKey()
	second, _ := ec.NewPrivateKey()
	now := h.clock.Now()
	if _, err := os.Stat(h.store.bindingKeyPath); !os.IsNotExist(err) {
		t.Fatalf("binding key exists before first signed send: %v", err)
	}

	if err := h.send(view.ID, secret, "unsigned"); !errors.Is(err, ErrSenderSignature) {
		t.Fatalf("unsigned send: %v", err)
	}
	if _, err := h.store.Send(signedSend(t, first, view.ID, secret, "hello", now)); err != nil {
		t.Fatalf("first signed send: %v", err)
	}
	info, err := os.Stat(h.store.bindingKeyPath)
	if err != nil {
		t.Fatalf("binding key file: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("binding key mode = %o, want 600", info.Mode().Perm())
	}
	keyFile, err := os.ReadFile(h.store.bindingKeyPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(keyFile) != 1+bindingKeyBytes || keyFile[0] != bindingKeyVersion {
		t.Fatalf("binding key format = version %d, %d bytes", keyFile[0], len(keyFile))
	}
	if _, err := h.store.Send(signedSend(t, second, view.ID, secret, "intruder", now)); !errors.Is(err, ErrSenderSignature) {
		t.Fatalf("other key after binding: %v", err)
	}
	if _, err := h.store.Send(signedSend(t, first, view.ID, secret, "again", now)); err != nil {
		t.Fatalf("bound key again: %v", err)
	}
	// The signature covers the body, the queue and the time.
	req := signedSend(t, first, view.ID, secret, "signed body", now)
	req.Body = []byte("swapped body")
	if _, err := h.store.Send(req); !errors.Is(err, ErrSenderSignature) {
		t.Fatalf("swapped body: %v", err)
	}
	req = signedSend(t, first, view.ID, secret, "late", now.Add(-DefaultSignatureWindow-time.Second))
	if _, err := h.store.Send(req); !errors.Is(err, ErrSenderSignature) {
		t.Fatalf("stale time: %v", err)
	}
	req = signedSend(t, first, view.ID, secret, "x", now)
	req.Time = "0" + req.Time
	if _, err := h.store.Send(req); !errors.Is(err, ErrSenderSignature) {
		t.Fatalf("non-canonical time: %v", err)
	}
	other, otherSecret := h.create(t, owner, QueueOptions{SecureFirstUse: ptr(true)})
	req = signedSend(t, first, view.ID, otherSecret, "x", now)
	req.ID = other.ID
	if _, err := h.store.Send(req); !errors.Is(err, ErrSenderSignature) {
		t.Fatalf("signature for another queue: %v", err)
	}
	// A wrong secret is still the plain refusal, signed or not.
	if _, err := h.store.Send(signedSend(t, first, view.ID, "wrong", "x", now)); err != ErrRefused {
		t.Fatalf("signed send with wrong secret: %v", err)
	}
	if h.sink.count() != 2 {
		t.Fatalf("delivered %d, want 2", h.sink.count())
	}

	// No public answer, no record and no key in the database holds the key.
	keyHex := hex.EncodeToString(first.PubKey().Compressed())
	list, err := h.store.List(owner)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(list)
	if bytes.Contains(raw, []byte(keyHex)) {
		t.Fatal("owner list shows the bound key")
	}
	bound := false
	for _, v := range list {
		if v.ID == view.ID {
			bound = v.SenderBound
		}
	}
	if !bound {
		t.Fatal("view does not report the queue as bound")
	}
	rec, ok, err := h.store.getRecord(view.ID)
	if err != nil || !ok {
		t.Fatalf("bound record: %v, found %v", err, ok)
	}
	legacy := recomputableBindingHash(view.ID, first.PubKey().Compressed())
	if rec.BoundKeyHash == legacy {
		t.Fatal("stored binding can be recomputed from the database and candidate sender key")
	}
	for _, kv := range h.dumpDB(t) {
		for _, needle := range [][]byte{[]byte(keyHex), first.PubKey().Compressed(), []byte(legacy), keyFile[1:]} {
			if bytes.Contains(kv[0], needle) || bytes.Contains(kv[1], needle) {
				t.Fatalf("sender verifier material stored under %q", kv[0])
			}
		}
	}
	admin, _ := h.store.AdminList()
	raw, _ = json.Marshal(admin)
	if bytes.Contains(raw, []byte(keyHex)) {
		t.Fatal("admin list shows the bound key")
	}

	// Turning the option off forgets the binding; on again starts unbound.
	if _, err := h.store.Update(owner, view.ID, QueueOptions{SecureFirstUse: ptr(false)}); err != nil {
		t.Fatal(err)
	}
	if err := h.send(view.ID, secret, "plain"); err != nil {
		t.Fatalf("after off: %v", err)
	}
	if _, err := h.store.Update(owner, view.ID, QueueOptions{SecureFirstUse: ptr(true)}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.Send(signedSend(t, second, view.ID, secret, "new binder", now)); err != nil {
		t.Fatalf("rebind after on: %v", err)
	}
}

func TestSecureFirstUseBindingKeyFailuresDoNotRebind(t *testing.T) {
	for _, test := range []struct {
		name     string
		breakKey func(*testing.T, string)
	}{
		{name: "missing", breakKey: func(t *testing.T, path string) {
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "unreadable", breakKey: func(t *testing.T, path string) {
			if err := os.Chmod(path, 0); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			h := newHarness(t, Options{})
			owner := testOwner(t)
			bound, boundSecret := h.create(t, owner, QueueOptions{SecureFirstUse: ptr(true)})
			unbound, unboundSecret := h.create(t, owner, QueueOptions{SecureFirstUse: ptr(true)})
			key, _ := ec.NewPrivateKey()
			if _, err := h.store.Send(signedSend(t, key, bound.ID, boundSecret, "bind", h.clock.Now())); err != nil {
				t.Fatal(err)
			}
			test.breakKey(t, h.store.bindingKeyPath)
			for name, req := range map[string]SendRequest{
				"bound":   signedSend(t, key, bound.ID, boundSecret, "again", h.clock.Now()),
				"unbound": signedSend(t, key, unbound.ID, unboundSecret, "first", h.clock.Now()),
			} {
				if _, err := h.store.Send(req); !errors.Is(err, ErrSenderSignature) {
					t.Errorf("%s send with broken binding key: %v", name, err)
				}
			}
			rec, _, _ := h.store.getRecord(unbound.ID)
			if rec.BoundKeyHash != "" {
				t.Fatal("unbound queue was silently rebound")
			}
		})
	}
}

func TestSenderSignatureWindowEdgesAndExtremes(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	window := DefaultSignatureWindow
	key, _ := ec.NewPrivateKey()
	id := "1234567890abcdef1234567890abcdef"
	tests := []struct {
		name     string
		signedAt int64
		accepted bool
	}{
		{name: "minimum", signedAt: math.MinInt64},
		{name: "overflowing ancient", signedAt: math.MinInt64 + now.Unix()},
		{name: "lower edge", signedAt: now.Add(-window).Unix(), accepted: true},
		{name: "upper edge", signedAt: now.Add(window).Unix(), accepted: true},
		{name: "maximum", signedAt: math.MaxInt64},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			timeText := strconv.FormatInt(test.signedAt, 10)
			body := []byte(test.name)
			sig, err := message.Sign(SignedPreimage(id, timeText, body), key, nil)
			if err != nil {
				t.Fatal(err)
			}
			_, err = verifySenderSignature(id, SendRequest{Body: body, Time: timeText, Signature: sig}, now, window)
			if (err == nil) != test.accepted {
				t.Fatalf("accepted = %v, error = %v", err == nil, err)
			}
		})
	}
}

func TestSecureFirstUseSurvivesRotation(t *testing.T) {
	h := newHarness(t, Options{})
	owner := testOwner(t)
	view, secret := h.create(t, owner, QueueOptions{SecureFirstUse: ptr(true)})
	key, _ := ec.NewPrivateKey()
	intruder, _ := ec.NewPrivateKey()
	if _, err := h.store.Send(signedSend(t, key, view.ID, secret, "a", h.clock.Now())); err != nil {
		t.Fatal(err)
	}
	newSecret, _, err := h.store.Rotate(owner, view.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.Send(signedSend(t, intruder, view.ID, newSecret, "b", h.clock.Now())); !errors.Is(err, ErrSenderSignature) {
		t.Fatalf("rotation reset the binding: %v", err)
	}
	if _, err := h.store.Send(signedSend(t, key, view.ID, newSecret, "c", h.clock.Now())); err != nil {
		t.Fatal(err)
	}
}

func TestMalformedSignaturesDoNotPanic(t *testing.T) {
	h := newHarness(t, Options{})
	view, secret := h.create(t, testOwner(t), QueueOptions{SecureFirstUse: ptr(true)})
	key, _ := ec.NewPrivateKey()
	good := signedSend(t, key, view.ID, secret, "x", h.clock.Now())
	addressed, err := message.Sign(SignedPreimage(view.ID, good.Time, good.Body), key, key.PubKey())
	if err != nil {
		t.Fatal(err)
	}
	junk := append([]byte(nil), good.Signature[:brc77KeyEnd+1]...)
	junk = append(junk, bytes.Repeat([]byte{0x30}, 40)...)
	for name, sig := range map[string][]byte{
		"empty":     nil,
		"short":     good.Signature[:10],
		"truncated": good.Signature[:brc77MinAnyone],
		"junk der":  junk,
		"addressed": addressed,
	} {
		req := good
		req.Signature = sig
		if _, err := h.store.Send(req); !errors.Is(err, ErrSenderSignature) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if h.sink.count() != 0 {
		t.Fatal("a malformed signature was accepted")
	}
}
