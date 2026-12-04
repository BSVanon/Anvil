package netguard

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"sync"
)

// ErrOverlaySendLimit is returned before a limited overlay request is dialed.
var ErrOverlaySendLimit = errors.New("netguard: good neighbour send limit reached")

// OverlayTrafficHook observes every overlay-protocol request guarded by the
// shared default transport. Implementations must keep per-host state bounded.
type OverlayTrafficHook interface {
	AllowOverlaySend(host string, gasp bool) (allowed, firstBlocked bool)
	RecordOverlayRefusal(host string)
}

type overlayTrafficTransport struct {
	base http.RoundTripper
}

type overlayExchangeKey struct{}

type overlayExchange struct {
	hook    OverlayTrafficHook
	host    string
	refusal sync.Once
}

// OverlayTransport applies the shared overlay traffic hook to a netguard
// transport used by a client that cannot use http.DefaultClient.
func OverlayTransport(base http.RoundTripper) http.RoundTripper {
	return &overlayTrafficTransport{base: base}
}

func (t *overlayTrafficTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	req, err := beginOverlayRequest(req)
	if err != nil {
		return nil, err
	}
	resp, err := t.base.RoundTrip(req)
	recordOverlayResponse(req, resp)
	return resp, err
}

func (t *overlayTrafficTransport) CloseIdleConnections() {
	if closer, ok := t.base.(interface{ CloseIdleConnections() }); ok {
		closer.CloseIdleConnections()
	}
}

var overlayTraffic struct {
	sync.RWMutex
	hook OverlayTrafficHook
}

// SetOverlayTrafficHook replaces the process hook and returns a restoration
// function. The daemon installs one hook after configuration is loaded.
func SetOverlayTrafficHook(hook OverlayTrafficHook) func() {
	overlayTraffic.Lock()
	prior := overlayTraffic.hook
	overlayTraffic.hook = hook
	overlayTraffic.Unlock()
	return func() {
		overlayTraffic.Lock()
		overlayTraffic.hook = prior
		overlayTraffic.Unlock()
	}
}

func currentOverlayTrafficHook() OverlayTrafficHook {
	overlayTraffic.RLock()
	defer overlayTraffic.RUnlock()
	return overlayTraffic.hook
}

func overlayRequest(req *http.Request) (gasp bool, ok bool) {
	switch {
	case isGASPNode(req), isGASPSync(req):
		return true, true
	case isSubmit(req), isLookup(req):
		return false, true
	default:
		return false, false
	}
}

// beginOverlayRequest marks the exchange in its context. Layered guarded
// transports therefore share one hook observation instead of each wrapper
// counting the same HTTP request.
func beginOverlayRequest(req *http.Request) (*http.Request, error) {
	if req.Context().Value(overlayExchangeKey{}) != nil {
		return req, nil
	}
	gasp, ok := overlayRequest(req)
	hook := currentOverlayTrafficHook()
	if !ok || hook == nil {
		return req, nil
	}
	host := strings.ToLower(req.URL.Host)
	exchange := &overlayExchange{hook: hook, host: host}
	req = req.WithContext(context.WithValue(req.Context(), overlayExchangeKey{}, exchange))
	allowed, firstBlocked := hook.AllowOverlaySend(host, gasp)
	if gasp {
		return req, nil
	}
	if allowed {
		return req, nil
	}
	if req.Body != nil {
		_ = req.Body.Close()
	}
	if firstBlocked {
		slog.Warn("good neighbour blocked overlay send at per-host limit", "host", host)
	}
	return req, ErrOverlaySendLimit
}

func recordOverlayResponse(req *http.Request, resp *http.Response) {
	if resp == nil || resp.StatusCode < 400 || resp.StatusCode > 599 {
		return
	}
	exchange, ok := req.Context().Value(overlayExchangeKey{}).(*overlayExchange)
	if !ok {
		return
	}
	exchange.refusal.Do(func() { exchange.hook.RecordOverlayRefusal(exchange.host) })
}
