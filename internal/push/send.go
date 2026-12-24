package push

import (
	"context"
	"io"
	"net/http"
	"net/url"

	"github.com/BSVanon/Anvil/internal/netguard"
)

// pushTTL is how long a push service holds an undelivered wake-up (seconds).
// A wake-up carries nothing, so an old one is worth little.
const pushTTL = "3600"

// newPushClient is the netguard Public client every push goes through, or the
// test client in opts. It never follows a redirect: a 3xx would move a
// capability URL's traffic somewhere the owner never registered, so it counts
// as a failed push.
func newPushClient(opts Options) *http.Client {
	client := opts.Client
	if client == nil {
		client = netguard.PublicClient(netguard.Options{Timeout: opts.PushTimeout})
	}
	redirectless := *client
	redirectless.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &redirectless
}

func (h *Hub) worker() {
	defer h.wg.Done()
	for st := range h.jobs {
		if h.ctx.Err() != nil {
			pushesShed.Inc() // closing: a queued push that has not started is dropped
			continue
		}
		h.send(h.currentSub(st))
		h.finished(st)
	}
}

// subject is the VAPID sub claim: whatever opts.Subject returns, checked to be
// a mailto: or https: URI (a bare email gets mailto:), else omitted.
func (h *Hub) subject() string {
	if h.opts.Subject == nil {
		return ""
	}
	return SubjectClaim(h.opts.Subject(), "")
}

// send makes one contentless push: an empty-body POST with TTL, Urgency and a
// VAPID Authorization header. A 404 or 410 ends the subscription; any other
// failure keeps it. It logs a failure by class only.
func (h *Hub) send(sub *Subscription) {
	if !h.store.Current(sub) {
		return
	}
	u, err := url.Parse(sub.Endpoint)
	if err != nil {
		pushesFailed.Inc()
		return
	}
	key, pub := h.store.nodeKey, h.store.nodePub
	if sub.key != nil {
		key, pub = sub.key, sub.VAPIDPublic
	}
	now := h.opts.Now()
	token, err := signJWT(key, originOf(u), h.subject(), now, jwtLifetime)
	if err != nil {
		pushesFailed.Inc()
		return
	}
	ctx, cancel := context.WithTimeout(h.ctx, h.opts.PushTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, sub.Endpoint, http.NoBody)
	if err != nil {
		pushesFailed.Inc()
		return
	}
	req.Header.Set("TTL", pushTTL)
	req.Header.Set("Urgency", "normal")
	req.Header.Set("Authorization", "vapid t="+token+", k="+pub)
	resp, err := netguard.PublicDo(h.client, req)
	if err != nil {
		pushesFailed.Inc()
		h.opts.Logger.Warn("web push failed", "class", netguard.ErrorClass(err))
		return
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
	_ = resp.Body.Close()
	switch {
	case resp.StatusCode >= 200 && resp.StatusCode < 300:
		pushesSent.Inc()
		h.store.markUsed(sub, now)
	case resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone:
		if removed, derr := h.store.DeleteIf(sub); derr != nil {
			pushesFailed.Inc()
			h.opts.Logger.Warn("web push subscription removal failed")
		} else if removed {
			pushesDropped.Inc()
			h.Forget(sub.Owner, sub.DeviceID)
		}
	default:
		pushesFailed.Inc()
		h.opts.Logger.Warn("web push refused", "status", resp.StatusCode)
	}
}
