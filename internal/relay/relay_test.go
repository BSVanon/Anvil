package relay

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/netguard"
)

const testID = "0123456789abcdef0123456789abcdef"

type stubTransport struct {
	calls []*http.Request
	reply func(*http.Request) (*http.Response, error)
}

func (s *stubTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	s.calls = append(s.calls, req)
	return s.reply(req)
}

func answer(status int, header http.Header, body string) func(*http.Request) (*http.Response, error) {
	return func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: status, Header: header, Body: io.NopCloser(strings.NewReader(body))}, nil
	}
}

func TestParseDestinationAcceptsOnlyTheExactShape(t *testing.T) {
	for _, good := range []string{
		"https://node.example/q/" + testID,
		"https://node.example:8443/q/" + testID,
		"https://93.184.216.34/q/" + testID,
		"https://[2606:4700:4700::1111]:443/q/" + testID,
	} {
		if _, err := ParseDestination(good); err != nil {
			t.Errorf("refused %q: %v", good, err)
		}
	}
	for name, bad := range map[string]string{
		"empty":            "",
		"http":             "http://node.example/q/" + testID,
		"upper scheme":     "HTTPS://node.example/q/" + testID,
		"ftp":              "ftp://node.example/q/" + testID,
		"no path":          "https://node.example",
		"wrong path":       "https://node.example/queue/" + testID,
		"extra segment":    "https://node.example/q/" + testID + "/x",
		"trailing slash":   "https://node.example/q/" + testID + "/",
		"prefix segment":   "https://node.example/x/q/" + testID,
		"short id":         "https://node.example/q/abcd",
		"upper id":         "https://node.example/q/" + strings.ToUpper(testID),
		"non-hex id":       "https://node.example/q/" + strings.Repeat("z", 32),
		"query":            "https://node.example/q/" + testID + "?a=1",
		"empty query":      "https://node.example/q/" + testID + "?",
		"fragment":         "https://node.example/q/" + testID + "#x",
		"userinfo":         "https://user:pass@node.example/q/" + testID,
		"encoded":          "https://node.example/q/%30" + testID[1:],
		"backslash":        "https://node.example\\@evil.example/q/" + testID,
		"space":            "https://node.example/q/" + testID + " ",
		"dot segments":     "https://node.example/q/../q/" + testID,
		"port zero":        "https://node.example:0/q/" + testID,
		"port too big":     "https://node.example:70000/q/" + testID,
		"port text":        "https://node.example:abc/q/" + testID,
		"loopback v4":      "https://127.0.0.1/q/" + testID,
		"loopback v4 port": "https://127.0.0.1:8443/q/" + testID,
		"loopback v6":      "https://[::1]/q/" + testID,
		"loopback mapped":  "https://[::ffff:127.0.0.1]/q/" + testID,
		"localhost":        "https://localhost/q/" + testID,
		"sub localhost":    "https://a.localhost/q/" + testID,
		"private 10":       "https://10.0.0.1/q/" + testID,
		"private 172":      "https://172.16.0.1/q/" + testID,
		"private 192":      "https://192.168.1.1/q/" + testID,
		"link local":       "https://169.254.169.254/q/" + testID,
		"unique local v6":  "https://[fd00::1]/q/" + testID,
		"short ip form":    "https://127.1/q/" + testID,
		"unspecified":      "https://0.0.0.0/q/" + testID,
	} {
		if _, err := ParseDestination(bad); !errors.Is(err, ErrDestination) {
			t.Errorf("%s: accepted %q (err %v)", name, bad, err)
		}
	}
}

func TestForwardRefusesBeforeAnyRequest(t *testing.T) {
	stub := &stubTransport{reply: answer(200, nil, "")}
	netguard.SetRoundTripperForTest(t, stub)
	r := New(Options{MaxBodyBytes: 8, PerOwnerPerMinute: 60})
	if _, err := r.Forward(context.Background(), Request{Destination: "https://10.1.2.3/q/" + testID}); !errors.Is(err, ErrDestination) {
		t.Fatalf("private = %v", err)
	}
	if _, err := r.Forward(context.Background(), Request{Destination: "https://node.example/q/" + testID, Body: []byte("123456789")}); !errors.Is(err, ErrBodyTooLarge) {
		t.Fatalf("oversize = %v", err)
	}
	if len(stub.calls) != 0 {
		t.Fatalf("%d requests left the node", len(stub.calls))
	}
}

func TestForwardPassThroughHeaders(t *testing.T) {
	stub := &stubTransport{reply: answer(200, nil, "ok")}
	netguard.SetRoundTripperForTest(t, stub)
	r := New(Options{MaxBodyBytes: 1 << 20, PerOwnerPerMinute: 60})
	in := http.Header{}
	in["X-Anvil-Capability"] = []string{"secret-1"}
	in["X-Bsv-Payment"] = []string{`{"a":  1,"b":"x y"}`}
	in["X-Bsv-Channel-Update"] = []string{"update-1", "update-2"}
	in["X-Bsv-Channel-Id"] = []string{"chan"}
	in["Authorization"] = []string{"PrivateToken abc.def"}
	if _, err := r.Forward(context.Background(), Request{
		Destination: "https://node.example:8443/q/" + testID, Body: []byte("payload"),
		ContentType: "application/octet-stream", Header: in,
	}); err != nil {
		t.Fatal(err)
	}
	if len(stub.calls) != 1 {
		t.Fatalf("calls = %d", len(stub.calls))
	}
	got := stub.calls[0]
	if got.Method != http.MethodPost || got.URL.String() != "https://node.example:8443/q/"+testID {
		t.Fatalf("request = %s %s", got.Method, got.URL)
	}
	want := http.Header{
		"Content-Type":         {"application/octet-stream"},
		"X-Anvil-Capability":   {"secret-1"},
		"X-Bsv-Payment":        {`{"a":  1,"b":"x y"}`},
		"X-Bsv-Channel-Update": {"update-1", "update-2"},
		"X-Bsv-Channel-Id":     {"chan"},
		"Authorization":        {"PrivateToken abc.def"},
		"User-Agent":           {""},
	}
	if len(got.Header) != len(want) {
		t.Fatalf("headers = %v", got.Header)
	}
	for k, v := range want {
		if strings.Join(got.Header[k], "\x00") != strings.Join(v, "\x00") {
			t.Errorf("%s = %q, want %q", k, got.Header[k], v)
		}
	}
	body, _ := io.ReadAll(got.Body)
	if string(body) != "payload" {
		t.Fatalf("body = %q", body)
	}
}

// Forward refuses, and sends nothing, when its header holds a name or an
// Authorization scheme the pass-through rule does not admit: it never drops
// a header silently.
func TestForwardRefusesAHeaderItDoesNotPass(t *testing.T) {
	stub := &stubTransport{reply: answer(200, nil, "")}
	netguard.SetRoundTripperForTest(t, stub)
	r := New(Options{MaxBodyBytes: 1 << 20, PerOwnerPerMinute: 60})
	for name, in := range map[string]http.Header{
		"bearer":       {"Authorization": {"Bearer operator-token"}},
		"basic":        {"Authorization": {"Basic dXNlcjpwdw=="}},
		"scheme text":  {"Authorization": {"PrivateTokens x"}},
		"empty":        {"Authorization": {""}},
		"cookie":       {"Cookie": {"a=b"}},
		"BRC-31":       {"X-Bsv-Auth-Signature": {"sig"}},
		"forwarded":    {"X-Forwarded-For": {"198.51.100.7"}},
		"relay header": {"X-Anvil-Relay-To": {"https://node.example/q/" + testID}},
		"one bad":      {"X-Bsv-Payment": {"ok"}, "User-Agent": {"client/1"}},
	} {
		if _, err := r.Forward(context.Background(), Request{Destination: "https://node.example/q/" + testID, Header: in}); !errors.Is(err, ErrHeaderRefused) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	if len(stub.calls) != 0 {
		t.Fatalf("%d requests left the node", len(stub.calls))
	}
}

func TestForwardRefusesABadContentType(t *testing.T) {
	stub := &stubTransport{reply: answer(200, nil, "")}
	netguard.SetRoundTripperForTest(t, stub)
	r := New(Options{MaxBodyBytes: 1 << 20, PerOwnerPerMinute: 60})
	for _, ct := range []string{"text/plain\r\nX-Injected: 1", "text/plain\x00", "no slash", "text/plain; charset"} {
		if _, err := r.Forward(context.Background(), Request{Destination: "https://node.example/q/" + testID, ContentType: ct}); !errors.Is(err, ErrBadRequest) {
			t.Errorf("%q: err = %v", ct, err)
		}
	}
	if len(stub.calls) != 0 {
		t.Fatalf("%d requests left the node", len(stub.calls))
	}
}

// A 1xx final answer is refused at once and its body closed; a 101 body is a
// raw connection that nothing else ends.
func TestForwardRefusesA1xxAnswerAndClosesIt(t *testing.T) {
	closed := make(chan struct{})
	netguard.SetRoundTripperForTest(t, &stubTransport{reply: func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusSwitchingProtocols, Header: http.Header{}, Body: closeSignal{closed}}, nil
	}})
	r := New(Options{MaxBodyBytes: 1 << 20, PerOwnerPerMinute: 60})
	if _, err := r.Forward(context.Background(), Request{Destination: "https://node.example/q/" + testID}); !errors.Is(err, ErrUnreachable) {
		t.Fatalf("101 = %v", err)
	}
	select {
	case <-closed:
	default:
		t.Fatal("the 101 body was not closed")
	}
}

type closeSignal struct{ closed chan struct{} }

func (c closeSignal) Read([]byte) (int, error) { select {} }
func (c closeSignal) Close() error             { close(c.closed); return nil }

// Reading the answer body runs under the relay's deadline: a body that never
// ends is closed when it passes.
func TestForwardClosesAnAnswerBodyAtTheDeadline(t *testing.T) {
	closed := make(chan struct{})
	netguard.SetRoundTripperForTest(t, &stubTransport{reply: func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: blockUntilClosed{closed: closed, unblock: make(chan struct{})}}, nil
	}})
	r := New(Options{MaxBodyBytes: 1 << 20, PerOwnerPerMinute: 60, Timeout: 200 * time.Millisecond})
	done := make(chan error, 1)
	go func() {
		_, err := r.Forward(context.Background(), Request{Destination: "https://node.example/q/" + testID})
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, ErrUnreachable) {
			t.Fatalf("err = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Forward outlived its deadline")
	}
	select {
	case <-closed:
	default:
		t.Fatal("the body was not closed")
	}
}

type blockUntilClosed struct {
	closed  chan struct{}
	unblock chan struct{}
}

func (b blockUntilClosed) Read([]byte) (int, error) {
	<-b.unblock
	return 0, io.ErrClosedPipe
}

func (b blockUntilClosed) Close() error {
	select {
	case <-b.closed:
	default:
		close(b.closed)
		close(b.unblock)
	}
	return nil
}

func TestForwardRefusesAnswerHeadersOverTheCap(t *testing.T) {
	big := http.Header{"X-Bsv-Payment-Filler": {strings.Repeat("a", maxAnswerHeaderBytes)}}
	netguard.SetRoundTripperForTest(t, &stubTransport{reply: answer(402, big, "")})
	r := New(Options{MaxBodyBytes: 1 << 20, PerOwnerPerMinute: 60})
	if _, err := r.Forward(context.Background(), Request{Destination: "https://node.example/q/" + testID}); !errors.Is(err, ErrResponseTooLarge) {
		t.Fatalf("headers over the cap = %v", err)
	}
	// Headers the relay does not pass do not count.
	ignored := http.Header{"X-Other": {strings.Repeat("a", 4*maxAnswerHeaderBytes)}, "X-Bsv-Payment-Ok": {"1"}}
	netguard.SetRoundTripperForTest(t, &stubTransport{reply: answer(402, ignored, "")})
	if _, err := r.Forward(context.Background(), Request{Destination: "https://node.example/q/" + testID}); err != nil {
		t.Fatalf("ignored headers counted: %v", err)
	}
}

func TestInFlightPerOwnerAndNodeWide(t *testing.T) {
	r := New(Options{MaxBodyBytes: 8, PerOwnerPerMinute: 60, MaxInFlight: 6})
	var releases []func()
	for i := 0; i < MaxInFlightPerOwner; i++ {
		rel, ok := r.Acquire("a")
		if !ok {
			t.Fatalf("slot %d refused", i)
		}
		releases = append(releases, rel)
	}
	if _, ok := r.Acquire("a"); ok {
		t.Fatal("a fifth slot for one owner")
	}
	rb, ok := r.Acquire("b")
	if !ok {
		t.Fatal("another owner shares the per-owner cap")
	}
	if _, ok := r.Acquire("c"); !ok {
		t.Fatal("slot 6 refused")
	}
	if _, ok := r.Acquire("d"); ok {
		t.Fatal("a slot past the node-wide cap")
	}
	releases[0]()
	releases[0]() // a second release changes nothing
	if _, ok := r.Acquire("d"); !ok {
		t.Fatal("a released slot was not freed")
	}
	if _, ok := r.Acquire("e"); ok {
		t.Fatal("the double release freed two slots")
	}
	rb()
	if n := len(r.flights.perOwner); n != 3 {
		t.Fatalf("owners tracked = %d, want 3", n)
	}
}

func TestForwardAnswerKeepsOnlyContentTypeAndPaymentHeaders(t *testing.T) {
	header := http.Header{}
	header["Content-Type"] = []string{"application/json"}
	header["X-Bsv-Payment-Satoshis-Required"] = []string{"5"}
	header["X-Bsv-Channel-Balance"] = []string{"9"}
	header["Set-Cookie"] = []string{"a=b"}
	header["Location"] = []string{"https://elsewhere.example/"}
	header["X-Bsv-Auth-Identity-Key"] = []string{"02ff"}
	header["Server"] = []string{"dest/1"}
	netguard.SetRoundTripperForTest(t, &stubTransport{reply: answer(402, header, `{"need":"pay"}`)})
	r := New(Options{MaxBodyBytes: 1 << 20, PerOwnerPerMinute: 60})
	resp, err := r.Forward(context.Background(), Request{Destination: "https://node.example/q/" + testID})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Status != 402 || string(resp.Body) != `{"need":"pay"}` || len(resp.Header) != 3 ||
		resp.Header.Get("Content-Type") != "application/json" ||
		resp.Header.Get("X-Bsv-Payment-Satoshis-Required") != "5" || resp.Header.Get("X-Bsv-Channel-Balance") != "9" {
		t.Fatalf("response = %d %v %q", resp.Status, resp.Header, resp.Body)
	}
}

func TestForwardRefusesRedirectAndOversizeAnswer(t *testing.T) {
	netguard.SetRoundTripperForTest(t, &stubTransport{reply: answer(302, http.Header{"Location": {"https://other.example/q/" + testID}}, "")})
	r := New(Options{MaxBodyBytes: 1 << 20, PerOwnerPerMinute: 60})
	if _, err := r.Forward(context.Background(), Request{Destination: "https://node.example/q/" + testID}); !errors.Is(err, ErrRedirect) {
		t.Fatalf("redirect = %v", err)
	}
	netguard.SetRoundTripperForTest(t, &stubTransport{reply: answer(200, nil, strings.Repeat("x", MaxResponseBytes+1))})
	if _, err := r.Forward(context.Background(), Request{Destination: "https://node.example/q/" + testID}); !errors.Is(err, ErrResponseTooLarge) {
		t.Fatalf("oversize answer = %v", err)
	}
	netguard.SetRoundTripperForTest(t, &stubTransport{reply: answer(200, nil, strings.Repeat("x", MaxResponseBytes))})
	if resp, err := r.Forward(context.Background(), Request{Destination: "https://node.example/q/" + testID}); err != nil || len(resp.Body) != MaxResponseBytes {
		t.Fatalf("answer at the cap = %v", err)
	}
}

func TestForwardErrorsNameNoDestination(t *testing.T) {
	netguard.SetRoundTripperForTest(t, &stubTransport{reply: func(req *http.Request) (*http.Response, error) {
		return nil, errors.New("dial tcp " + req.URL.Host + ": connection refused")
	}})
	r := New(Options{MaxBodyBytes: 1 << 20, PerOwnerPerMinute: 60})
	_, err := r.Forward(context.Background(), Request{Destination: "https://secret-host.example/q/" + testID})
	if !errors.Is(err, ErrUnreachable) || strings.Contains(err.Error(), "secret-host") || strings.Contains(err.Error(), testID) {
		t.Fatalf("error = %v", err)
	}
}

func TestLimiterRefillsAndKeysByOwner(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	l := newLimiter(func() time.Time { return now })
	for i := 0; i < 3; i++ {
		if ok, _ := l.take("a", 3); !ok {
			t.Fatalf("take %d refused", i)
		}
	}
	ok, wait := l.take("a", 3)
	if ok || wait != 20*time.Second {
		t.Fatalf("fourth = %v, wait %v", ok, wait)
	}
	if ok, _ := l.take("b", 3); !ok {
		t.Fatal("another owner shares the bucket")
	}
	now = now.Add(20 * time.Second)
	if ok, _ := l.take("a", 3); !ok {
		t.Fatal("no token after the refill interval")
	}
	now = now.Add(10 * time.Minute)
	l.take("c", 3)
	if len(l.buckets) != 1 {
		t.Fatalf("idle buckets kept: %d", len(l.buckets))
	}
}
