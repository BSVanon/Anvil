package netguard

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

// advertisedHost is a stand-in for a host that a peer advertised: a loopback
// server that counts the requests it receives.
func advertisedHost(t *testing.T) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = io.WriteString(w, `{}`)
	}))
	t.Cleanup(srv.Close)
	return srv, &hits
}

func resetOperatorHosts(t *testing.T) {
	t.Helper()
	prior := operatorHosts.Load()
	t.Cleanup(func() { operatorHosts.Store(prior) })
}

// post sends the request each overlay exchange makes through the installed
// http.DefaultClient: a lookup, a submit or a GASP page.
func post(t *testing.T, base, path string) error {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, base+path, strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	switch path {
	case "/lookup":
		req.Header.Set("X-Aggregation", "yes")
	case "/submit":
		req.Header.Set("X-Topics", `["tm_x"]`)
	}
	resp, err := http.DefaultClient.Do(req)
	if resp != nil {
		_ = resp.Body.Close()
	}
	return err
}

// A host the operator did not name is a host learned from the network. Once
// the operator's hosts are set, the installed DefaultClient never reaches a
// loopback or private address for it, on any overlay exchange.
func TestInstalledClientRefusesAnUnlistedLoopbackHost(t *testing.T) {
	resetOperatorHosts(t)
	Install()
	srv, hits := advertisedHost(t)
	SetOperatorHosts([]string{"https://tracker.example", "peer.example:8333"})
	for _, path := range []string{"/lookup", "/submit", "/requestSyncResponse", "/requestForeignGASPNode"} {
		err := post(t, srv.URL, path)
		if err == nil || !errors.Is(err, ErrRefused) {
			t.Errorf("%s to an unlisted loopback host: err = %v, want ErrRefused", path, err)
		}
	}
	if hits.Load() != 0 {
		t.Fatalf("the unlisted loopback host received %d requests", hits.Load())
	}
}

// With no operator hosts at all, nothing is trusted: the same refusal.
func TestInstalledClientTrustsNoHostWhenTheListIsEmpty(t *testing.T) {
	resetOperatorHosts(t)
	Install()
	srv, hits := advertisedHost(t)
	SetOperatorHosts(nil)
	if err := post(t, srv.URL, "/lookup"); !errors.Is(err, ErrRefused) {
		t.Fatalf("err = %v, want ErrRefused", err)
	}
	if hits.Load() != 0 {
		t.Fatalf("received %d requests", hits.Load())
	}
}

// A host the operator named keeps its Trusted treatment, so a peer or tracker
// on the operator's own network still works, by URL or by host:port.
func TestInstalledClientStillReachesAnOperatorHost(t *testing.T) {
	resetOperatorHosts(t)
	Install()
	srv, hits := advertisedHost(t)
	host := strings.TrimPrefix(srv.URL, "http://")
	for _, entry := range []string{srv.URL, host, strings.ToUpper(srv.URL)} {
		before := hits.Load()
		SetOperatorHosts([]string{entry})
		if err := post(t, srv.URL, "/lookup"); err != nil {
			t.Fatalf("entry %q: operator host refused: %v", entry, err)
		}
		if hits.Load() != before+1 {
			t.Fatalf("entry %q: the operator host was not reached", entry)
		}
	}
}

// Until the node sets the list, every host stays Trusted, as before.
func TestInstalledClientTrustsEveryHostUntilTheListIsSet(t *testing.T) {
	resetOperatorHosts(t)
	Install()
	operatorHosts.Store(nil)
	srv, hits := advertisedHost(t)
	if err := post(t, srv.URL, "/lookup"); err != nil || hits.Load() != 1 {
		t.Fatalf("unset list: err %v, hits %d", err, hits.Load())
	}
}

// A trusted host cannot hand the client on to an unlisted one: each redirect
// hop is judged by its own host.
func TestInstalledClientRefusesARedirectToAnUnlistedHost(t *testing.T) {
	resetOperatorHosts(t)
	Install()
	target, targetHits := advertisedHost(t)
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, strings.Replace(target.URL, "127.0.0.1", "localhost", 1)+"/lookup", http.StatusTemporaryRedirect)
	}))
	defer front.Close()
	SetOperatorHosts([]string{front.URL})
	if err := post(t, front.URL, "/lookup"); err == nil {
		t.Fatal("a redirect to an unlisted host was followed")
	}
	if targetHits.Load() != 0 {
		t.Fatalf("the redirect target received %d requests", targetHits.Load())
	}
}

// TestEntryHost: an entry names scheme + host + port, with the scheme's default
// port filled in. The port is part of the identity (a private host named on one
// port is not trusted on another), so the earlier host-only keys are gone.
func TestEntryHost(t *testing.T) {
	for entry, want := range map[string][]string{
		"https://Tracker.Example":        {"https://tracker.example:443"},
		"https://tracker.example:443":    {"https://tracker.example:443"},
		"https://tracker.example:8443/x": {"https://tracker.example:8443"},
		"http://tracker.example":         {"http://tracker.example:80"},
		"wss://seed.example/ws":          {"wss://seed.example:443"},
		"ws://seed.example":              {"ws://seed.example:80"},
		"http://10.0.0.5:9333":           {"http://10.0.0.5:9333"},
		"peer.example:8333":              {"http://peer.example:8333", "https://peer.example:8333"},
		"[::1]:9333":                     {"http://[::1]:9333", "https://[::1]:9333"},
		"https://[::1]:9333":             {"https://[::1]:9333"},
		"peer.example":                   {"http://peer.example:80", "https://peer.example:443"},
		"  ":                             nil,
		"":                               nil,
	} {
		got := entryKeys(entry)
		if len(got) != len(want) {
			t.Errorf("entryKeys(%q) = %v, want %v", entry, got, want)
			continue
		}
		for i := range want {
			if got[i] != want[i] {
				t.Errorf("entryKeys(%q) = %v, want %v", entry, got, want)
			}
		}
	}
}

// An operator host matches on scheme, host and port. Naming one port of a
// loopback host does not make another port of it Trusted.
func TestOperatorHostMatchesThePortToo(t *testing.T) {
	resetOperatorHosts(t)
	Install()
	srv, hits := advertisedHost(t)
	SetOperatorHosts([]string{"http://127.0.0.1:1"})
	if err := post(t, srv.URL, "/lookup"); !errors.Is(err, ErrRefused) {
		t.Fatalf("another port of a named host: err = %v, want ErrRefused", err)
	}
	if hits.Load() != 0 {
		t.Fatalf("another port of a named host received %d requests", hits.Load())
	}
}

// A named host with no port is the scheme's default port only, and the other
// scheme is another origin.
func TestOperatorHostDefaultPortIsExact(t *testing.T) {
	resetOperatorHosts(t)
	SetOperatorHosts([]string{"https://tracker.example", "http://plain.example:80"})
	for url, want := range map[string]bool{
		"https://tracker.example/lookup":      false,
		"https://tracker.example:443/lookup":  false,
		"https://tracker.example:8443/lookup": true,
		"http://tracker.example/lookup":       true,
		"http://plain.example/lookup":         false,
		"https://plain.example/lookup":        true,
	} {
		req := newRequest(t, http.MethodPost, url)
		if got := publicRoute(req); got != want {
			t.Errorf("publicRoute(%s) = %v, want %v", url, got, want)
		}
	}
}

// publicStub answers every request on the Public transport: the first host
// redirects (307, so the POST and its body go on) to to, any other host is
// answered and recorded.
type publicStub struct {
	first, to string
	seen      []string
}

func (p *publicStub) RoundTrip(req *http.Request) (*http.Response, error) {
	p.seen = append(p.seen, req.URL.Host)
	resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{}`)), Request: req, ProtoMajor: 1, ProtoMinor: 1}
	if req.URL.Host == p.first {
		resp.StatusCode = http.StatusTemporaryRedirect
		resp.Header.Set("Location", p.to)
	}
	return resp, nil
}

func swapPublic(t *testing.T, rt http.RoundTripper) {
	t.Helper()
	g := http.DefaultClient.Transport.(*guard)
	prior := g.public
	g.public = rt
	t.Cleanup(func() { g.public = prior })
}

// Once a hop of a redirect chain was Public, every later hop is Public, even a
// hop to a host the operator named: a host learned from the network cannot hand
// the client on to the operator's private hosts.
func TestPublicRedirectStaysPublicIntoAnOperatorHost(t *testing.T) {
	resetOperatorHosts(t)
	Install()
	named, namedHits := advertisedHost(t)
	stub := &publicStub{first: "learned.example", to: named.URL + "/lookup"}
	swapPublic(t, stub)
	SetOperatorHosts([]string{named.URL})
	// The stub's reply is not a valid lookup answer, so the call may end in an
	// error; what matters is where each hop went.
	_ = post(t, "https://learned.example", "/lookup")
	if namedHits.Load() != 0 {
		t.Fatalf("the operator host received %d requests from a Public redirect chain", namedHits.Load())
	}
	if len(stub.seen) != 2 {
		t.Fatalf("the Public leg carried hops %v, want the learned host and the redirect target", stub.seen)
	}
}

// A chain of operator hosts stays Trusted.
func TestTrustedRedirectIntoAnotherOperatorHostStaysTrusted(t *testing.T) {
	resetOperatorHosts(t)
	Install()
	target, targetHits := advertisedHost(t)
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/lookup", http.StatusTemporaryRedirect)
	}))
	defer front.Close()
	SetOperatorHosts([]string{front.URL, target.URL})
	if err := post(t, front.URL, "/lookup"); err != nil {
		t.Fatalf("operator chain: %v", err)
	}
	if targetHits.Load() != 1 {
		t.Fatalf("the operator target received %d requests, want 1", targetHits.Load())
	}
}

// URLs that operator-named peers announced are trusted at their exact origin
// until the source stops announcing them.
func TestAnnouncedHostsAreTrustedAtTheirExactOrigin(t *testing.T) {
	resetOperatorHosts(t)
	t.Cleanup(func() { SetAnnouncedHosts("topic", nil) })
	SetOperatorHosts(nil)
	SetAnnouncedHosts("topic", []string{"https://lan.example:8443"})
	for url, want := range map[string]bool{
		"https://lan.example:8443/lookup": false,
		"https://lan.example/lookup":      true,
		"https://lan.example:9443/lookup": true,
		"http://lan.example:8443/lookup":  true,
	} {
		if got := publicRoute(newRequest(t, http.MethodPost, url)); got != want {
			t.Errorf("publicRoute(%s) = %v, want %v", url, got, want)
		}
	}
	SetAnnouncedHosts("topic", nil)
	if !publicRoute(newRequest(t, http.MethodPost, "https://lan.example:8443/lookup")) {
		t.Error("a host the source stopped announcing is still trusted")
	}
}
