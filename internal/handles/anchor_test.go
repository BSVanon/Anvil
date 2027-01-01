package handles

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

const (
	exampleCertifierHex = "0371f0ec5992a9d38e09fe528e367890969c66eaebdb01b4d35a2fc0d61251b3f9"
	rotatedCertifierHex = "0279be667ef9dcbbac55a06295ce870b07029bfcdb2dce28d959f2815b16f81798"
	testDomain          = "anchor.example"
)

// BRC-169 Appendix A.2.
const exampleManifest = `{
  "name": "LkUp",
  "metanet": {
    "trust": {
      "name": "LkUp",
      "note": "Handle registry and messagebox for the LkUp ecosystem",
      "icon": "https://lkup.net/icon.png",
      "publicKey": "` + exampleCertifierHex + `"
    },
    "handles": {
      "version": "1.0",
      "resolve": "https://lkup.net/.well-known/metanet-handles/resolve",
      "search": "https://lkup.net/.well-known/metanet-handles/search",
      "messagebox": "https://messagebox.lkup.net",
      "aliases": ["lkup"],
      "commands": []
    }
  }
}`

func tlsManifest(t *testing.T, serve http.HandlerFunc) *http.Transport {
	t.Helper()
	server := httptest.NewTLSServer(serve)
	t.Cleanup(server.Close)
	u, err := url.Parse(server.URL)
	require.NoError(t, err)
	tr := server.Client().Transport.(*http.Transport).Clone()
	tr.TLSClientConfig.ServerName = u.Hostname()
	tr.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, u.Host)
	}
	t.Cleanup(tr.CloseIdleConnections)
	return tr
}

func anchorReader(t *testing.T, opts AnchorOptions) *AnchorReader {
	t.Helper()
	r, err := NewAnchorReader(opts)
	require.NoError(t, err)
	return r
}

func TestAnchorBRC169Manifest(t *testing.T) {
	now := time.Unix(120, 0)
	tr := tlsManifest(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.URL.Path != "/manifest.json" || r.Host != "lkup.net" ||
			r.UserAgent() != "Anvil manifest" || r.Header.Get("Cookie") != "" || r.Header.Get("Authorization") != "" {
			t.Errorf("unexpected manifest request: %s %s %s %v", r.Method, r.Host, r.URL.Path, r.Header)
		}
		fmt.Fprint(w, exampleManifest)
	})
	reader := anchorReader(t, AnchorOptions{Transport: tr, Now: func() time.Time { return now }})
	d, err := ParseDomain("LKUP.NET")
	require.NoError(t, err)
	got, outcome := reader.Lookup(t.Context(), d, 0)
	require.Equal(t, AnchorOK, outcome)
	require.Equal(t, Anchor{Domain: d, CertifierKey: exampleCertifierHex, HandlesMajor: 1, Epoch: 1, FetchedAt: now,
		ResolveURL: "https://lkup.net/.well-known/metanet-handles/resolve", MessageBox: "https://messagebox.lkup.net"}, got)
}

func manifestWith(key, handles string) string {
	return fmt.Sprintf(`{"metanet":{"trust":{"publicKey":%q}%s}}`, key, handles)
}

const handlesV1 = `,"handles":{"version":"1.92"}`

func TestAnchorOutcomes(t *testing.T) {
	valid := manifestWith(exampleCertifierHex, handlesV1)
	for _, tc := range []struct {
		name, body string
		status     int
		want       AnchorOutcome
	}{
		{"minor", valid, 200, AnchorOK},
		{"size limit", valid + strings.Repeat(" ", (64<<10)-len(valid)), 200, AnchorOK},
		{"no handles", manifestWith(exampleCertifierHex, ""), 200, AnchorNoHandles},
		{"major", manifestWith(exampleCertifierHex, `,"handles":{"version":"2.0"}`), 200, AnchorNonConforming},
		{"version missing", manifestWith(exampleCertifierHex, `,"handles":{}`), 200, AnchorNonConforming},
		{"version type", manifestWith(exampleCertifierHex, `,"handles":{"version":1}`), 200, AnchorNonConforming},
		{"no key field", `{"metanet":{"trust":{},"handles":{"version":"1.0"}}}`, 200, AnchorNonConforming},
		{"wrong key prefix", manifestWith("04"+exampleCertifierHex[2:], handlesV1), 200, AnchorNonConforming},
		{"invalid point", manifestWith("02"+strings.Repeat("f", 64), handlesV1), 200, AnchorNonConforming},
		{"missing", "", 404, AnchorAbsent},
		{"gone", "", 410, AnchorAbsent},
		{"server error", valid, 500, AnchorUnavailable},
		{"other client error", valid, 403, AnchorUnavailable},
		{"oversize", valid + strings.Repeat(" ", (64<<10)+1-len(valid)), 200, AnchorUnavailable},
		{"syntax", `{"metanet":`, 200, AnchorUnavailable},
		{"trailing JSON", valid + "{}", 200, AnchorUnavailable},
		{"wrong shape", `[]`, 200, AnchorUnavailable},
		{"private messagebox", manifestWith(exampleCertifierHex, `,"handles":{"version":"1.0","messagebox":"https://192.168.1.1"}`), 200, AnchorOK},
		{"messagebox query", manifestWith(exampleCertifierHex, `,"handles":{"version":"1.0","messagebox":"https://mb.example/?q=1"}`), 200, AnchorOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tr := tlsManifest(t, func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				fmt.Fprint(w, tc.body)
			})
			reader := anchorReader(t, AnchorOptions{Transport: tr})
			got, outcome := reader.Lookup(t.Context(), testDomain, 0)
			require.Equal(t, tc.want, outcome)
			if tc.want == AnchorOK {
				require.Equal(t, "https://anchor.example/.well-known/metanet-handles/resolve", got.ResolveURL)
				require.Empty(t, got.MessageBox)
			} else {
				require.Zero(t, got)
			}
		})
	}
}

type manifestTransport func(*http.Request) (*http.Response, error)

func (f manifestTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestAnchorTransportFailures(t *testing.T) {
	for _, tc := range []struct {
		name    string
		timeout bool
	}{
		{"network", false}, {"timeout", true}, {"caller cancellation", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			transport := manifestTransport(func(req *http.Request) (*http.Response, error) {
				if !tc.timeout {
					return nil, errors.New("unreachable")
				}
				if tc.name == "caller cancellation" {
					cancel()
				}
				<-req.Context().Done()
				return nil, req.Context().Err()
			})
			reader := anchorReader(t, AnchorOptions{Transport: transport, Timeout: 20 * time.Millisecond})
			_, outcome := reader.Lookup(ctx, testDomain, 0)
			require.Equal(t, AnchorUnavailable, outcome)
		})
	}
	tr := tlsManifest(t, func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, exampleManifest) })
	tr.TLSClientConfig.ServerName = "untrusted.example"
	reader := anchorReader(t, AnchorOptions{Transport: tr})
	_, outcome := reader.Lookup(t.Context(), testDomain, 0)
	require.Equal(t, AnchorUnavailable, outcome)
}

func TestAnchorRedirects(t *testing.T) {
	var foreignHits atomic.Int32
	other := tlsManifest(t, func(w http.ResponseWriter, _ *http.Request) {
		foreignHits.Add(1)
		fmt.Fprint(w, exampleManifest)
	})
	for _, tc := range []struct {
		name, target string
		hops         int
		want         AnchorOutcome
	}{
		{"three", "", 3, AnchorOK},
		{"four", "", 4, AnchorUnavailable},
		{"host", "https://foreign.example/end", 0, AnchorUnavailable},
		{"port", "https://anchor.example:444/end", 0, AnchorUnavailable},
		{"scheme", "http://anchor.example/end", 0, AnchorUnavailable},
		{"private", "https://127.0.0.1/end", 0, AnchorUnavailable},
		{"credentials", "https://user@anchor.example/end", 0, AnchorUnavailable},
		{"default port", "https://ANCHOR.example:443/end", 0, AnchorOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var hits atomic.Int32
			tr := tlsManifest(t, func(w http.ResponseWriter, r *http.Request) {
				n := hits.Add(1)
				if r.Referer() != "" || r.Header.Get("Cookie") != "" {
					t.Error("redirect carried a Referer or Cookie")
				}
				http.SetCookie(w, &http.Cookie{Name: "manifest", Value: "secret", Path: "/"})
				switch {
				case n == 1 && tc.target != "":
					http.Redirect(w, r, tc.target, http.StatusFound)
				case int(n) <= tc.hops:
					http.Redirect(w, r, "/hop/"+strconv.Itoa(int(n)), http.StatusFound)
				default:
					fmt.Fprint(w, exampleManifest)
				}
			})
			transport := manifestTransport(func(r *http.Request) (*http.Response, error) {
				if !strings.EqualFold(r.URL.Hostname(), testDomain) || r.URL.Port() == "444" || r.URL.Scheme != "https" {
					return other.RoundTrip(r)
				}
				return tr.RoundTrip(r)
			})
			reader := anchorReader(t, AnchorOptions{Transport: transport})
			_, outcome := reader.Lookup(t.Context(), testDomain, 0)
			require.Equal(t, tc.want, outcome)
			require.Zero(t, foreignHits.Load())
			if tc.target == "" {
				require.EqualValues(t, min(4, tc.hops+1), hits.Load())
			}
		})
	}
}

func TestAnchorCacheAndEpoch(t *testing.T) {
	now := time.Unix(120, 0)
	body, status, hits := manifestWith(exampleCertifierHex, handlesV1), 200, 0
	reader := anchorReader(t, AnchorOptions{Now: func() time.Time { return now }, CacheAge: 30 * time.Second,
		Transport: manifestTransport(func(r *http.Request) (*http.Response, error) {
			hits++
			return manifestResponse(r, status, body), nil
		})})
	check := func(want AnchorOutcome, key string, epoch uint64, wantHits int) {
		t.Helper()
		a, out := reader.Lookup(t.Context(), testDomain, 5*time.Second)
		require.Equal(t, want, out)
		require.Equal(t, key, a.CertifierKey)
		require.Equal(t, epoch, a.Epoch)
		require.Equal(t, wantHits, hits)
	}
	check(AnchorOK, exampleCertifierHex, 1, 1)
	now = now.Add(4 * time.Second)
	check(AnchorOK, exampleCertifierHex, 1, 1)
	now = now.Add(time.Second)
	body = manifestWith(strings.ToUpper(rotatedCertifierHex), handlesV1)
	check(AnchorOK, rotatedCertifierHex, 2, 2)
	now = now.Add(5 * time.Second)
	check(AnchorOK, rotatedCertifierHex, 2, 3)
	now = now.Add(30 * time.Second)
	status = 500
	_, out := reader.Lookup(t.Context(), testDomain, time.Hour)
	require.Equal(t, AnchorUnavailable, out)
	require.Equal(t, 4, hits)
	now = now.Add(9 * time.Second)
	check(AnchorUnavailable, "", 0, 4)
	now = now.Add(time.Second)
	status = 404
	check(AnchorAbsent, "", 0, 5)
	now = now.Add(59 * time.Second)
	check(AnchorAbsent, "", 0, 5)
	now = now.Add(time.Second)
	status, body = 200, manifestWith(exampleCertifierHex, handlesV1)
	check(AnchorOK, exampleCertifierHex, 3, 6)
}

func TestAnchorPinsAndDebugPrivacy(t *testing.T) {
	var logs bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(old) })
	slog.Debug("log capture active")
	now := time.Unix(120, 0)
	key, online := exampleCertifierHex, true
	reader := anchorReader(t, AnchorOptions{TrustPins: []string{"ANCHOR.example=" + strings.ToUpper(exampleCertifierHex)}, Now: func() time.Time { return now },
		Transport: manifestTransport(func(r *http.Request) (*http.Response, error) {
			if !online {
				return nil, fmt.Errorf("failed to retrieve %s with key %s", r.URL, key)
			}
			return manifestResponse(r, http.StatusOK, manifestWith(key, handlesV1)), nil
		})})
	a, out := reader.Lookup(t.Context(), testDomain, time.Second)
	require.Equal(t, AnchorOK, out)
	require.True(t, a.Pinned)
	now, key = now.Add(time.Second), rotatedCertifierHex
	a, out = reader.Lookup(t.Context(), testDomain, time.Second)
	require.Equal(t, AnchorPinMismatch, out)
	require.Zero(t, a)
	require.EqualValues(t, 1, reader.AnchorPinMismatchCount())
	a, out = reader.Lookup(t.Context(), testDomain, time.Second)
	require.Equal(t, AnchorUnavailable, out)
	require.Zero(t, a)
	require.EqualValues(t, 1, reader.AnchorPinMismatchCount())
	now, online = now.Add(10*time.Second), false
	a, out = reader.Lookup(t.Context(), testDomain, time.Second)
	require.Equal(t, AnchorUnavailable, out)
	require.Zero(t, a)
	require.EqualValues(t, 1, reader.AnchorPinMismatchCount())
	require.Contains(t, logs.String(), "log capture active")
	for _, secret := range []string{testDomain, "/manifest.json", exampleCertifierHex, rotatedCertifierHex, "https://"} {
		require.NotContains(t, logs.String(), secret)
	}
}

type waitingContext struct {
	context.Context
	once   sync.Once
	wait   chan struct{}
	resume <-chan struct{}
}

func (c *waitingContext) Done() <-chan struct{} {
	c.once.Do(func() {
		close(c.wait)
		if c.resume != nil {
			<-c.resume
		}
	})
	return c.Context.Done()
}

func TestAnchorSingleflightAndCapacity(t *testing.T) {
	started, release := make(chan string, 6), make(chan struct{})
	var open sync.Once
	defer open.Do(func() { close(release) })
	reader := anchorReader(t, AnchorOptions{Transport: manifestTransport(func(r *http.Request) (*http.Response, error) {
		started <- r.URL.Host
		<-release
		return manifestResponse(r, 200, manifestWith(exampleCertifierHex, handlesV1)), nil
	})})
	results := make(chan AnchorOutcome, 5)
	lookup := func(ctx context.Context, d Domain) {
		_, out := reader.Lookup(ctx, d, 0)
		results <- out
	}
	for _, domain := range []Domain{testDomain, "b.example", "c.example", "d.example"} {
		go lookup(t.Context(), domain)
		select {
		case host := <-started:
			require.Equal(t, string(domain), host)
		case <-time.After(time.Second):
			t.Fatal("manifest fetch did not start")
		}
	}
	go lookup(t.Context(), "busy.example")
	select {
	case busy := <-results:
		require.Equal(t, AnchorUnavailable, busy)
	case <-started:
		t.Fatal("a fifth manifest fetch started")
	case <-time.After(time.Second):
		t.Fatal("the fifth lookup did not return busy")
	}
	waiter := &waitingContext{Context: t.Context(), wait: make(chan struct{})}
	go lookup(waiter, testDomain)
	select {
	case <-waiter.wait:
	case <-time.After(time.Second):
		t.Fatal("same-domain lookup did not join the fetch")
	}
	open.Do(func() { close(release) })
	for range 5 {
		require.Equal(t, AnchorOK, <-results)
	}
	require.Empty(t, started)
	_, outcome := reader.Lookup(t.Context(), "busy.example", 0)
	require.Equal(t, AnchorOK, outcome)
	require.Equal(t, "busy.example", <-started)
}

func manifestResponse(r *http.Request, status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Request: r}
}

func TestAnchorInvalidResolveUsesDefault(t *testing.T) {
	for _, tc := range []struct{ name, field string }{
		{"relative", `"/resolve"`},
		{"plaintext", `"http://anchor.example/resolve"`},
		{"websocket", `"wss://anchor.example/resolve"`},
		{"private", `"https://192.168.1.1/resolve"`},
		{"non-string", `42`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := manifestWith(exampleCertifierHex, `,"handles":{"version":"1.0","resolve":`+tc.field+`}`)
			got, out := parseAnchorManifest(testDomain, []byte(body))
			require.Equal(t, AnchorOK, out)
			require.Equal(t, "https://anchor.example/.well-known/metanet-handles/resolve", got.ResolveURL)
		})
	}
}
