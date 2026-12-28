package netguard

import (
	"bytes"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"testing"
)

type trafficHook struct {
	mu       sync.Mutex
	allowed  bool
	first    bool
	sends    []bool
	hosts    []string
	refusals int
}

func (h *trafficHook) AllowOverlaySend(host string, gasp bool) (bool, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.hosts = append(h.hosts, host)
	h.sends = append(h.sends, gasp)
	first := h.first
	h.first = false
	return h.allowed, first
}

func (h *trafficHook) RecordOverlayRefusal(string) {
	h.mu.Lock()
	h.refusals++
	h.mu.Unlock()
}

type hookRoundTripper struct {
	calls int
}

func (r *hookRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	r.calls++
	return &http.Response{
		StatusCode: http.StatusServiceUnavailable,
		Header:     make(http.Header),
		Body:       io.NopCloser(strings.NewReader("")),
		Request:    req,
	}, nil
}

type oversizedRefusalRoundTripper struct{}

func (oversizedRefusalRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	return &http.Response{
		StatusCode:    http.StatusServiceUnavailable,
		ContentLength: 2,
		Header:        make(http.Header),
		Body:          io.NopCloser(strings.NewReader("xx")),
		Request:       req,
	}, nil
}

func TestOverlayTrafficHookCoversEveryProtocolPath(t *testing.T) {
	hook := &trafficHook{allowed: true}
	restore := SetOverlayTrafficHook(hook)
	t.Cleanup(restore)

	paths := []struct {
		path string
		gasp bool
	}{
		{path: "/submit"},
		{path: "/lookup"},
		{path: "/requestSyncResponse", gasp: true},
		{path: "/requestForeignGASPNode", gasp: true},
	}
	for _, item := range paths {
		base := &hookRoundTripper{}
		guard := &guard{base: base, maxBytes: MaxResponseBytes, maxSteakBytes: MaxSteakBytes}
		req := newRequest(t, http.MethodPost, "https://PEER.example"+item.path)
		resp, err := guard.RoundTrip(req)
		if err != nil {
			t.Fatalf("%s: %v", item.path, err)
		}
		_ = resp.Body.Close()
		if base.calls != 1 {
			t.Fatalf("%s base calls = %d, want 1", item.path, base.calls)
		}
	}
	if len(hook.sends) != len(paths) || hook.refusals != len(paths) {
		t.Fatalf("sends=%v refusals=%d", hook.sends, hook.refusals)
	}
	for i, item := range paths {
		if hook.sends[i] != item.gasp || hook.hosts[i] != "peer.example" {
			t.Fatalf("path %s observed gasp=%t host=%q", item.path, hook.sends[i], hook.hosts[i])
		}
	}
}

func TestOverlayTrafficHookBlocksBeforeDialAndLogsFirstBlock(t *testing.T) {
	hook := &trafficHook{first: true}
	restore := SetOverlayTrafficHook(hook)
	t.Cleanup(restore)
	base := &hookRoundTripper{}
	guard := &guard{base: base, maxBytes: MaxResponseBytes}

	previous := slog.Default()
	var logs bytes.Buffer
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })

	for range 2 {
		_, err := guard.RoundTrip(newRequest(t, http.MethodPost, "https://peer.example/lookup"))
		if !errors.Is(err, ErrOverlaySendLimit) {
			t.Fatalf("blocked send error = %v", err)
		}
	}
	if base.calls != 0 {
		t.Fatalf("blocked requests dialed %d times", base.calls)
	}
	if got := strings.Count(logs.String(), "good neighbour blocked overlay send"); got != 1 {
		t.Fatalf("block logs = %d, want 1: %s", got, logs.String())
	}
	if strings.Contains(logs.String(), "peer.example") {
		t.Fatalf("overlay rate-limit diagnostic exposed the destination: %s", logs.String())
	}
}

func TestOverlayTransportSharesHookWithDefaultGuard(t *testing.T) {
	hook := &trafficHook{allowed: true}
	restore := SetOverlayTrafficHook(hook)
	t.Cleanup(restore)
	base := &hookRoundTripper{}
	transport := OverlayTransport(base)
	req := newRequest(t, http.MethodPost, "https://peer.example/member/requestSyncResponse")
	resp, err := transport.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if base.calls != 1 || len(hook.sends) != 1 || !hook.sends[0] || hook.refusals != 1 {
		t.Fatalf("calls=%d sends=%v refusals=%d", base.calls, hook.sends, hook.refusals)
	}
}

func installTestDefaultOverlayTransports(t *testing.T, base http.RoundTripper) {
	t.Helper()
	previousTransport := http.DefaultTransport
	previousClientTransport := http.DefaultClient.Transport
	http.DefaultTransport = OverlayTransport(base)
	http.DefaultClient.Transport = &guard{base: http.DefaultTransport, maxBytes: MaxResponseBytes, maxSteakBytes: MaxSteakBytes}
	t.Cleanup(func() {
		http.DefaultTransport = previousTransport
		http.DefaultClient.Transport = previousClientTransport
	})
}

func TestFreshHTTPClientGASPPullIsCountedOnce(t *testing.T) {
	// Even a hook reporting its push budget exhausted cannot refuse a pull.
	hook := &trafficHook{}
	restore := SetOverlayTrafficHook(hook)
	t.Cleanup(restore)
	base := &hookRoundTripper{}
	installTestDefaultOverlayTransports(t, base)

	req := newRequest(t, http.MethodPost, "https://peer.example/requestSyncResponse")
	resp, err := (&http.Client{}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if base.calls != 1 || len(hook.sends) != 1 || !hook.sends[0] || hook.refusals != 1 {
		t.Fatalf("calls=%d sends=%v refusals=%d", base.calls, hook.sends, hook.refusals)
	}
}

func TestFreshHTTPClientSubmitPastLimitIsRefused(t *testing.T) {
	hook := &trafficHook{}
	restore := SetOverlayTrafficHook(hook)
	t.Cleanup(restore)
	base := &hookRoundTripper{}
	installTestDefaultOverlayTransports(t, base)

	req := newRequest(t, http.MethodPost, "https://peer.example/submit")
	_, err := (&http.Client{}).Do(req)
	if !errors.Is(err, ErrOverlaySendLimit) || base.calls != 0 || len(hook.sends) != 1 {
		t.Fatalf("error=%v calls=%d sends=%v", err, base.calls, hook.sends)
	}
}

func TestDefaultHTTPClientOverlaySendIsCountedOnce(t *testing.T) {
	hook := &trafficHook{allowed: true}
	restore := SetOverlayTrafficHook(hook)
	t.Cleanup(restore)
	base := &hookRoundTripper{}
	installTestDefaultOverlayTransports(t, base)

	req := newRequest(t, http.MethodPost, "https://peer.example/lookup")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if base.calls != 1 || len(hook.sends) != 1 || hook.refusals != 1 {
		t.Fatalf("calls=%d sends=%v refusals=%d", base.calls, hook.sends, hook.refusals)
	}
}

func TestOverlayRefusalIsCountedBeforeGuardTransformsResponse(t *testing.T) {
	hook := &trafficHook{allowed: true}
	restore := SetOverlayTrafficHook(hook)
	t.Cleanup(restore)
	guard := &guard{base: oversizedRefusalRoundTripper{}, maxBytes: 1, maxSteakBytes: 1}

	_, err := guard.RoundTrip(newRequest(t, http.MethodPost, "https://peer.example/submit"))
	if !errors.Is(err, ErrResponseTooLarge) || hook.refusals != 1 {
		t.Fatalf("error=%v refusals=%d", err, hook.refusals)
	}
}
