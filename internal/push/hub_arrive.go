package push

import "time"

// arrival is what an arrival hook hands the hub: the owner and the scope, and
// nothing about the message.
type arrival struct {
	owner string
	scope Scope
}

// deviceState is the hub's per-device coalescing state.
type deviceState struct {
	sub      *Subscription
	lastSent time.Time
	timer    *time.Timer // the trailing push at the window's end, if scheduled
	queued   bool        // a push is in the queue or in flight
	again    bool        // an arrival came after that push started
}

func stateKey(sub *Subscription) string { return sub.Owner + "\x00" + sub.DeviceID }

// MessageBoxArrival records a message stored for owner in box. It never
// blocks: a full arrival queue sheds the arrival.
func (h *Hub) MessageBoxArrival(owner, box string) {
	h.post(arrival{owner: owner, scope: Scope{Kind: ScopeMessageBox, Name: box}})
}

// QueueArrival records a send stored for owner in the queue with the given ID.
// It never blocks.
func (h *Hub) QueueArrival(owner, queueID string) {
	h.post(arrival{owner: owner, scope: Scope{Kind: ScopeQueue, Name: queueID}})
}

func (h *Hub) post(a arrival) {
	select {
	case h.arrivals <- a:
	default:
		pushesShed.Inc()
	}
}

// run is the hub's goroutine: it looks up the subscriptions of each arrival,
// off the messagebox and capbox locks.
func (h *Hub) run() {
	defer h.wg.Done()
	for {
		select {
		case <-h.ctx.Done():
			return
		case a := <-h.arrivals:
			h.arrive(a.owner, a.scope)
		}
	}
}

// arrive applies the coalescing rule to each matching device: a device gets
// at most one push in any window. The first arrival after a quiet window
// pushes at once. An arrival after that push started gets one more push, at
// the window's end, so a device that fetched on the first push still learns of
// the later arrivals. A device has at most one push queued or in flight, and
// an arrival while one is queued adds none.
func (h *Hub) arrive(owner string, scope Scope) {
	subs := h.store.Match(owner, scope)
	if len(subs) == 0 {
		return
	}
	now := h.opts.Now()
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return
	}
	for _, sub := range subs {
		key := stateKey(sub)
		st := h.states[key]
		if st == nil || st.sub != sub {
			if st != nil && st.timer != nil {
				st.timer.Stop()
			}
			st = &deviceState{sub: sub}
			h.states[key] = st
		}
		switch {
		case st.timer != nil:
			// a push for the end of this window is already scheduled
		case st.queued:
			st.again = true
		default:
			h.scheduleLocked(key, st, now)
		}
	}
}

// scheduleLocked pushes now when the window since the last push is over, and
// otherwise at the window's end. The caller holds h.mu.
func (h *Hub) scheduleLocked(key string, st *deviceState, now time.Time) {
	if wait := h.opts.Window - now.Sub(st.lastSent); !st.lastSent.IsZero() && wait > 0 {
		st.timer = time.AfterFunc(wait, func() { h.windowEnded(key, st) })
		return
	}
	h.startLocked(st, now)
}

func (h *Hub) windowEnded(key string, st *deviceState) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed || h.states[key] != st || st.timer == nil {
		return
	}
	st.timer = nil
	h.startLocked(st, h.opts.Now())
}

// startLocked hands a push to the pool without blocking; a full queue sheds
// it. The caller holds h.mu.
func (h *Hub) startLocked(st *deviceState, now time.Time) {
	st.lastSent = now
	st.again = false
	select {
	case h.jobs <- st:
		st.queued = true
	default:
		pushesShed.Inc()
	}
}

// finished runs after a worker has made (or skipped) a device's push. If
// arrivals came meanwhile, the trailing push is scheduled for the window's end.
func (h *Hub) finished(st *deviceState) {
	h.mu.Lock()
	defer h.mu.Unlock()
	st.queued = false
	if h.closed || !st.again || st.timer != nil || h.states[stateKey(st.sub)] != st {
		return
	}
	h.scheduleLocked(stateKey(st.sub), st, h.opts.Now())
}

// Forget drops the hub's state for a deleted subscription, so a scheduled
// push for it does not fire.
func (h *Hub) Forget(owner, deviceID string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	key := owner + "\x00" + deviceID
	if st := h.states[key]; st != nil {
		if st.timer != nil {
			st.timer.Stop()
		}
		delete(h.states, key)
	}
}
