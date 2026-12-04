package push

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/counters"
)

func TestRegistrationAcceptsOnlyHTTPS(t *testing.T) {
	s := openTestStore(t, Limits{})
	for _, endpoint := range []string{
		"wss://push.example.net/x", "ws://push.example.net/x", "http://push.example.net/x",
		"ftp://push.example.net/x", "WSS://push.example.net/x", "//push.example.net/x",
	} {
		if err := s.Put(testSub("d", endpoint)); err == nil {
			t.Errorf("registration accepted %q", endpoint)
		}
		if _, err := CheckEndpoint(endpoint); err == nil {
			t.Errorf("CheckEndpoint accepted %q", endpoint)
		}
	}
	if err := s.Put(testSub("d", "HTTPS://Push.Example.NET/x")); err != nil {
		t.Fatalf("an https endpoint in upper case was refused: %v", err)
	}
}

func TestOriginIsRFC6454(t *testing.T) {
	for endpoint, want := range map[string]string{
		"https://Push.Example.NET/x":      "https://push.example.net",
		"https://push.example.net:443/x":  "https://push.example.net",
		"https://PUSH.example.net:8443/x": "https://push.example.net:8443",
		"https://[2606:4700::1111]:443/x": "https://[2606:4700::1111]",
	} {
		got, err := CheckEndpoint(endpoint)
		if err != nil || got != want {
			t.Errorf("origin of %q = %q, %v; want %q", endpoint, got, err, want)
		}
	}
}

func TestJWTAudIsTheNormalizedOrigin(t *testing.T) {
	svc := newFakeService(t)
	s := openTestStore(t, Limits{})
	h := newTestHub(t, s, testWindow, "")
	key, priv, pub := ownerKeyPair(t)
	sub := testSub("one", "https://Push.Example.NET:443/x")
	sub.VAPIDPrivate, sub.VAPIDPublic = priv, pub
	if err := s.Put(sub); err != nil {
		t.Fatal(err)
	}
	h.MessageBoxArrival(testOwner, "inbox")
	token, _ := bearer(t, svc.await(t, 1)[0].header)
	aud, _, _, err := VerifyJWT(token, &key.PublicKey)
	if err != nil || aud != "https://push.example.net" {
		t.Fatalf("aud = %q, %v", aud, err)
	}
}

func TestOwnerKeysAreStoredCanonicalAndSentCanonical(t *testing.T) {
	svc := newFakeService(t)
	s := openTestStore(t, Limits{})
	h := newTestHub(t, s, testWindow, "")
	key, priv, pub := ownerKeyPair(t)
	variants := map[string][2]string{
		"padded":     {priv + "=", pub + "="},
		"whitespace": {" " + priv + "\n", "\t" + pub + " \n"},
		"canonical":  {priv, pub},
	}
	for name, pair := range variants {
		sub := testSub(name, "https://push.example.net/"+name)
		sub.VAPIDPrivate, sub.VAPIDPublic = pair[0], pair[1]
		if err := s.Put(sub); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		stored := s.Match(testOwner, Scope{Kind: ScopeMessageBox, Name: "inbox"})
		for _, got := range stored {
			if got.DeviceID == name && (got.VAPIDPrivate != priv || got.VAPIDPublic != pub) {
				t.Errorf("%s: stored keys are not the canonical encoding", name)
			}
		}
	}
	raw := readAllSubFiles(t, s)
	if strings.Contains(raw, priv+"=") || strings.Contains(raw, pub+"=") || strings.Contains(raw, `\n`) {
		t.Fatal("a non-canonical key reached disk")
	}
	h.MessageBoxArrival(testOwner, "inbox")
	for _, req := range svc.await(t, len(variants)) {
		token, k := bearer(t, req.header)
		if k != pub {
			t.Errorf("k= is %q, want the canonical key", k)
		}
		if _, _, _, err := VerifyJWT(token, &key.PublicKey); err != nil {
			t.Errorf("jwt does not verify: %v", err)
		}
	}
}

func TestSubjectClaim(t *testing.T) {
	cases := []struct{ contact, publicURL, want string }{
		{"ops@node.example.net", "", "mailto:ops@node.example.net"},
		{"  ops@node.example.net ", "https://n.example.net", "mailto:ops@node.example.net"},
		{"mailto:ops@node.example.net", "", "mailto:ops@node.example.net"},
		{"https://node.example.net/contact", "", "https://node.example.net/contact"},
		{"Bob", "https://n.example.net", "https://n.example.net"},
		{"Telegram: @x", "https://n.example.net", "https://n.example.net"},
		{"Name <a@b.example>", "https://n.example.net", "https://n.example.net"},
		{"mailto:not an address", "https://n.example.net", "https://n.example.net"},
		{"", "https://n.example.net", "https://n.example.net"},
		{"", "http://n.example.net", ""},
		{"", "", ""},
		{"Bob", "", ""},
	}
	for _, c := range cases {
		if got := SubjectClaim(c.contact, c.publicURL); got != c.want {
			t.Errorf("SubjectClaim(%q, %q) = %q, want %q", c.contact, c.publicURL, got, c.want)
		}
	}
}

func TestOmittedSubjectLeavesNoSubClaim(t *testing.T) {
	svc := newFakeService(t)
	s := openTestStore(t, Limits{})
	h := newTestHub(t, s, testWindow, "Bob")
	key, priv, pub := ownerKeyPair(t)
	sub := testSub("one", "https://push.example.net/x")
	sub.VAPIDPrivate, sub.VAPIDPublic = priv, pub
	if err := s.Put(sub); err != nil {
		t.Fatal(err)
	}
	h.MessageBoxArrival(testOwner, "inbox")
	token, _ := bearer(t, svc.await(t, 1)[0].header)
	if _, claim, _, err := VerifyJWT(token, &key.PublicKey); err != nil || claim != "" {
		t.Fatalf("sub = %q, %v; want none", claim, err)
	}
}

func TestOpenDeletesCrashTempFilesAndCountsUnreadableSubscriptions(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir, Limits{MaxPerOwner: 10, MaxTotal: 100})
	if err != nil {
		t.Fatal(err)
	}
	_, priv, pub := ownerKeyPair(t)
	sub := testSub("one", "https://push.example.net/x")
	sub.VAPIDPrivate, sub.VAPIDPublic = priv, pub
	if err := s.Put(sub); err != nil {
		t.Fatal(err)
	}
	leftovers := []string{
		filepath.Join(dir, ".tmp-1234"), filepath.Join(dir, "subs", ".tmp-5678"),
	}
	for _, p := range leftovers {
		if err := os.WriteFile(p, []byte(priv), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	broken := filepath.Join(dir, "subs", "broken.json")
	if err := os.WriteFile(broken, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	before := counterTotal(t, "push_subscriptions_unreadable")
	reopened, err := Open(dir, Limits{MaxPerOwner: 10, MaxTotal: 100})
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range leftovers {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Errorf("crash leftover %s was not deleted", filepath.Base(p))
		}
	}
	if _, err := os.Stat(broken); err != nil {
		t.Error("an unparseable subscription file was deleted, not skipped")
	}
	if reopened.Count() != 1 {
		t.Fatalf("subscriptions after reload = %d, want 1", reopened.Count())
	}
	if got := counterTotal(t, "push_subscriptions_unreadable"); got != before+1 {
		t.Fatalf("unreadable counter moved by %d, want 1", got-before)
	}
}

func TestPushCountersAreOperatorOnly(t *testing.T) {
	for _, name := range []string{"push_sent", "push_failed", "push_subscriptions_dropped", "push_shed", "push_subscriptions_unreadable"} {
		if _, ok := counters.Default.Public().Totals[name]; ok {
			t.Errorf("%s is on the public view", name)
		}
		counterTotal(t, name) // registered and on the operator view
	}
}

// A hook hands the hub (owner, scope) and returns: it does not wait for the
// store's lock, which a registration holds across its fsync.
func TestArrivalHookReturnsWhileTheStoreLockIsHeld(t *testing.T) {
	newFakeService(t)
	s := openTestStore(t, Limits{})
	h := newTestHub(t, s, testWindow, "")
	putDirect(s, "one", "https://push.example.net/x")
	s.mu.Lock()
	done := make(chan struct{})
	go func() {
		h.MessageBoxArrival(testOwner, "inbox")
		h.QueueArrival(testOwner, "queue-id")
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		s.mu.Unlock()
		t.Fatal("an arrival hook blocked on the push store's lock")
	}
	s.mu.Unlock()
}

func TestFullArrivalQueueShedsAndCounts(t *testing.T) {
	s := openTestStore(t, Limits{})
	h := newTestHub(t, s, testWindow, "")
	s.mu.Lock() // the hub goroutine stalls on its first lookup
	before := counterTotal(t, "push_shed")
	for i := 0; i < defaultArrivals+50; i++ {
		h.MessageBoxArrival(testOwner, fmt.Sprintf("box%d", i))
	}
	s.mu.Unlock()
	if counterTotal(t, "push_shed") <= before {
		t.Fatal("arrivals dropped for a full channel were not counted as shed")
	}
}
