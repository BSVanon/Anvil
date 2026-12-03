package netguard

import (
	"net/http"
	"sync"
	"weak"
)

// lateBound holds, weakly, every transport built on the process-wide
// Network (by TrustedTransport, PublicTransport, TrustedClient and
// PublicClient), so Configure can close their idle pooled connections. A
// transport the caller drops is collected as usual.
var lateBound struct {
	mu   sync.Mutex
	list []weak.Pointer[http.Transport]
}

// trackLateBound records t. When the list is full it first drops the
// transports already collected, so it stays as long as the live set.
func trackLateBound(t *http.Transport) {
	lateBound.mu.Lock()
	defer lateBound.mu.Unlock()
	if len(lateBound.list) == cap(lateBound.list) {
		lateBound.list = liveTransports(lateBound.list, nil)
	}
	lateBound.list = append(lateBound.list, weak.Make(t))
}

// closeLateBoundIdle closes the idle connections of every live transport
// built on the process-wide Network.
func closeLateBoundIdle() {
	var transports []*http.Transport
	lateBound.mu.Lock()
	lateBound.list = liveTransports(lateBound.list, &transports)
	lateBound.mu.Unlock()
	for _, t := range transports {
		t.CloseIdleConnections()
	}
}

// liveTransports compacts list to the transports not yet collected, and
// appends each to out when out is not nil.
func liveTransports(list []weak.Pointer[http.Transport], out *[]*http.Transport) []weak.Pointer[http.Transport] {
	live := list[:0]
	for _, w := range list {
		if t := w.Value(); t != nil {
			live = append(live, w)
			if out != nil {
				*out = append(*out, t)
			}
		}
	}
	clear(list[len(live):])
	return live
}
