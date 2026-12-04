package push

import (
	"bytes"
	"crypto/ecdsa"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/netguard"
)

const testOwner = "02aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

// captured is one push as the fake push service saw it.
type captured struct {
	at     time.Time
	url    string
	method string
	header http.Header
	body   []byte
}

// fakeService stands in for a push service. It records every request and
// answers with status (a per-URL override wins).
type fakeService struct {
	mu       sync.Mutex
	got      []captured
	status   int
	byURL    map[string]int
	redirect string
}

func newFakeService(t *testing.T) *fakeService {
	t.Helper()
	f := &fakeService{status: http.StatusCreated, byURL: map[string]int{}}
	netguard.SetRoundTripperForTest(t, f)
	return f
}

func (f *fakeService) RoundTrip(req *http.Request) (*http.Response, error) {
	var body []byte
	if req.Body != nil {
		body, _ = io.ReadAll(req.Body)
		_ = req.Body.Close()
	}
	f.mu.Lock()
	f.got = append(f.got, captured{at: time.Now(), url: req.URL.String(), method: req.Method, header: req.Header.Clone(), body: body})
	status := f.status
	if s, ok := f.byURL[req.URL.String()]; ok {
		status = s
	}
	redirect := f.redirect
	f.mu.Unlock()
	h := http.Header{}
	if redirect != "" {
		h.Set("Location", redirect)
	}
	return &http.Response{StatusCode: status, Header: h, Body: io.NopCloser(bytes.NewReader(nil)), Request: req}, nil
}

func (f *fakeService) requests() []captured {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]captured(nil), f.got...)
}

// await waits up to two seconds for at least n requests.
func (f *fakeService) await(t *testing.T, n int) []captured {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if got := f.requests(); len(got) >= n {
			return got
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("fake push service saw %d requests, want %d", len(f.requests()), n)
	return nil
}

func openTestStore(t *testing.T, limits Limits) *Store {
	t.Helper()
	if limits.MaxPerOwner == 0 {
		limits.MaxPerOwner = 10
	}
	if limits.MaxTotal == 0 {
		limits.MaxTotal = 100
	}
	s, err := Open(t.TempDir(), limits)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func newTestHub(t *testing.T, s *Store, window time.Duration, subject string) *Hub {
	t.Helper()
	h := NewHub(s, Options{Window: window, Subject: func() string { return subject }})
	t.Cleanup(func() { _ = h.Close() })
	return h
}

func ownerKeyPair(t *testing.T) (*ecdsa.PrivateKey, string, string) {
	t.Helper()
	key, err := GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	priv, err := EncodePrivate(key)
	if err != nil {
		t.Fatal(err)
	}
	pub, err := EncodePublic(&key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	return key, priv, pub
}

func testSub(device, endpoint string) Subscription {
	return Subscription{
		Owner: testOwner, DeviceID: device, Endpoint: endpoint,
		Scope: Scope{Kind: ScopeMessageBox, Name: "inbox"},
	}
}

func bearer(t *testing.T, h http.Header) (token, key string) {
	t.Helper()
	auth := h.Get("Authorization")
	rest, ok := strings.CutPrefix(auth, "vapid t=")
	if !ok {
		t.Fatalf("Authorization header has no vapid scheme")
	}
	token, key, ok = strings.Cut(rest, ", k=")
	if !ok {
		t.Fatalf("Authorization header has no k=")
	}
	return token, key
}

// readAllSubFiles is every byte under the store's subscription directory.
func readAllSubFiles(t *testing.T, s *Store) string {
	t.Helper()
	var all strings.Builder
	dir := filepath.Join(s.dir, "subs")
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		raw, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		all.Write(raw)
	}
	return all.String()
}
