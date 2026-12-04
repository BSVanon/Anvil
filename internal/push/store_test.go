package push

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPairMatchesOrIsRefused(t *testing.T) {
	_, priv, pub := ownerKeyPair(t)
	if _, err := ParsePair(priv, pub); err != nil {
		t.Fatalf("a real pair was refused: %v", err)
	}
	_, otherPriv, otherPub := ownerKeyPair(t)
	for name, pair := range map[string][2]string{
		"public of another key":  {priv, otherPub},
		"private of another key": {otherPriv, pub},
		"empty public":           {priv, ""},
		"empty private":          {"", pub},
		"short private":          {priv[:20], pub},
		"short public":           {priv, pub[:40]},
		"not base64":             {"!!!", "???"},
		"public used as private": {pub, pub},
	} {
		if _, err := ParsePair(pair[0], pair[1]); !errors.Is(err, ErrKeyMismatch) {
			t.Errorf("%s: err = %v, want ErrKeyMismatch", name, err)
		}
	}
	// A refusal names no key.
	if _, err := ParsePair(priv, otherPub); strings.Contains(err.Error(), priv) || strings.Contains(err.Error(), otherPub) {
		t.Fatal("the error names a key")
	}
}

func TestStoreRefusesAMismatchedPairAndHalfAPair(t *testing.T) {
	s := openTestStore(t, Limits{})
	_, priv, _ := ownerKeyPair(t)
	_, _, otherPub := ownerKeyPair(t)
	sub := testSub("one", "https://push.example.net/one")
	sub.VAPIDPrivate, sub.VAPIDPublic = priv, otherPub
	if err := s.Put(sub); !errors.Is(err, ErrKeyMismatch) {
		t.Fatalf("mismatched pair: %v", err)
	}
	sub.VAPIDPublic = ""
	if err := s.Put(sub); !errors.Is(err, ErrKeyMismatch) {
		t.Fatalf("half a pair: %v", err)
	}
	if s.Count() != 0 {
		t.Fatal("a refused registration was stored")
	}
}

func TestSubscriptionKeysAreChecked(t *testing.T) {
	_, _, pub := ownerKeyPair(t) // a real 65-byte point
	if !CheckSubscriptionKeys(pub, "AAAAAAAAAAAAAAAAAAAAAA") {
		t.Fatal("a well-formed subscription was refused")
	}
	for _, bad := range [][2]string{{"", "AAAAAAAAAAAAAAAAAAAAAA"}, {pub, ""}, {pub, "AAAA"}, {"AAAA", "AAAAAAAAAAAAAAAAAAAAAA"}} {
		if CheckSubscriptionKeys(bad[0], bad[1]) {
			t.Errorf("accepted %v", bad)
		}
	}
}

func TestLimitsPerOwnerAndPerNode(t *testing.T) {
	s := openTestStore(t, Limits{MaxPerOwner: 2, MaxTotal: 3})
	other := "02bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	put := func(owner, device string) error {
		sub := testSub(device, "https://push.example.net/"+device)
		sub.Owner = owner
		return s.Put(sub)
	}
	if err := put(testOwner, "a"); err != nil {
		t.Fatal(err)
	}
	if err := put(testOwner, "b"); err != nil {
		t.Fatal(err)
	}
	if err := put(testOwner, "c"); !errors.Is(err, ErrOwnerLimit) {
		t.Fatalf("third device: %v", err)
	}
	// Registering a held device again replaces it and is never over a cap.
	if err := put(testOwner, "b"); err != nil {
		t.Fatalf("re-registering a held device: %v", err)
	}
	if err := put(other, "x"); err != nil {
		t.Fatal(err)
	}
	if err := put(other, "y"); !errors.Is(err, ErrStoreLimit) {
		t.Fatalf("fourth subscription on the node: %v", err)
	}
	if err := put(testOwner, "a"); err != nil {
		t.Fatalf("replacing at the node cap: %v", err)
	}
	if s.Count() != 3 {
		t.Fatalf("count = %d", s.Count())
	}
}

func TestDeviceIDAndScopeAreChecked(t *testing.T) {
	s := openTestStore(t, Limits{})
	for name, sub := range map[string]Subscription{
		"empty device":    testSub("", "https://push.example.net/x"),
		"long device":     testSub(strings.Repeat("d", 129), "https://push.example.net/x"),
		"control device":  testSub("a\nb", "https://push.example.net/x"),
		"no owner":        {DeviceID: "d", Endpoint: "https://push.example.net/x", Scope: Scope{Kind: ScopeQueue, Name: "q"}},
		"unknown kind":    {Owner: testOwner, DeviceID: "d", Endpoint: "https://push.example.net/x", Scope: Scope{Kind: "all", Name: "q"}},
		"empty scope":     {Owner: testOwner, DeviceID: "d", Endpoint: "https://push.example.net/x", Scope: Scope{Kind: ScopeQueue}},
		"endpoint length": testSub("d", "https://push.example.net/"+strings.Repeat("a", 2100)),
	} {
		if err := s.Put(sub); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}

func TestFilesAreOwnerOnlyAndSurviveAReopen(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir, Limits{MaxPerOwner: 5, MaxTotal: 5})
	if err != nil {
		t.Fatal(err)
	}
	_, priv, pub := ownerKeyPair(t)
	sub := testSub("one", "https://push.example.net/one")
	sub.VAPIDPrivate, sub.VAPIDPublic = priv, pub
	if err := s.Put(sub); err != nil {
		t.Fatal(err)
	}
	if err := s.Put(testSub("two", "https://push.example.net/two")); err != nil {
		t.Fatal(err)
	}
	var modes = map[string]os.FileMode{dir: 0o700, filepath.Join(dir, "subs"): 0o700, filepath.Join(dir, "vapid.key"): 0o600}
	files, _ := os.ReadDir(filepath.Join(dir, "subs"))
	if len(files) != 2 {
		t.Fatalf("%d subscription files, want 2", len(files))
	}
	for _, f := range files {
		modes[filepath.Join(dir, "subs", f.Name())] = 0o600
	}
	for path, want := range modes {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode().Perm(); got != want {
			t.Errorf("%s: mode %o, want %o", filepath.Base(path), got, want)
		}
	}
	if left, _ := filepath.Glob(filepath.Join(dir, "subs", ".tmp-*")); len(left) != 0 {
		t.Fatalf("temporary files left behind: %v", left)
	}

	reopened, err := Open(dir, Limits{MaxPerOwner: 5, MaxTotal: 5})
	if err != nil {
		t.Fatal(err)
	}
	if reopened.NodePublicKey() != s.NodePublicKey() {
		t.Fatal("the node key changed on reopen")
	}
	if reopened.Count() != 2 {
		t.Fatalf("reopened count = %d", reopened.Count())
	}
	got := reopened.Match(testOwner, Scope{Kind: ScopeMessageBox, Name: "inbox"})
	signs := 0
	for _, g := range got {
		if g.key != nil {
			signs++
		}
	}
	if len(got) != 2 || signs != 1 {
		t.Fatalf("reopened subscriptions = %d, %d with an owner key", len(got), signs)
	}
}

func TestReRegisteringRotatesTheKeyAndDeleteRemovesIt(t *testing.T) {
	s := openTestStore(t, Limits{})
	_, priv1, pub1 := ownerKeyPair(t)
	_, priv2, pub2 := ownerKeyPair(t)
	sub := testSub("one", "https://push.example.net/one")
	sub.VAPIDPrivate, sub.VAPIDPublic = priv1, pub1
	if err := s.Put(sub); err != nil {
		t.Fatal(err)
	}
	sub.VAPIDPrivate, sub.VAPIDPublic = priv2, pub2
	if err := s.Put(sub); err != nil {
		t.Fatal(err)
	}
	raw := readAllSubFiles(t, s)
	if strings.Contains(raw, priv1) || !strings.Contains(raw, priv2) {
		t.Fatal("the old key was not replaced by the new one")
	}
	if s.Count() != 1 {
		t.Fatalf("count = %d after a re-registration", s.Count())
	}
	if removed, err := s.Delete(testOwner, "one"); err != nil || !removed {
		t.Fatalf("delete = %v, %v", removed, err)
	}
	if raw := readAllSubFiles(t, s); raw != "" {
		t.Fatalf("a deleted subscription left %d bytes behind", len(raw))
	}
	if removed, _ := s.Delete(testOwner, "one"); removed {
		t.Fatal("deleted twice")
	}
}

func TestListShowsTheEndpointOriginAndNoKey(t *testing.T) {
	s := openTestStore(t, Limits{})
	_, priv, pub := ownerKeyPair(t)
	sub := testSub("one", "https://Push.Example.net:8443/wpush/v2/long-capability-token")
	sub.VAPIDPrivate, sub.VAPIDPublic = priv, pub
	if err := s.Put(sub); err != nil {
		t.Fatal(err)
	}
	devices := s.List(testOwner)
	if len(devices) != 1 || devices[0].EndpointOrigin != "https://push.example.net:8443" || devices[0].Platform != "web" {
		t.Fatalf("devices = %+v", devices)
	}
	if devices[0].Scope.Name != "inbox" || devices[0].CreatedAt == 0 {
		t.Fatalf("device = %+v", devices[0])
	}
	if len(s.List("02bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb")) != 0 {
		t.Fatal("another identity sees the device")
	}
}

func TestTamperedKeyFileFailsClosed(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir, Limits{MaxPerOwner: 1, MaxTotal: 1})
	if err != nil {
		t.Fatal(err)
	}
	_ = s
	if err := os.WriteFile(filepath.Join(dir, "vapid.key"), []byte("not a key"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(dir, Limits{MaxPerOwner: 1, MaxTotal: 1}); err == nil || strings.Contains(err.Error(), "not a key") {
		t.Fatalf("open with a bad key file: %v", err)
	}
}
