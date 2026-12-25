package push

// registrationFor returns the device's stored registration when it still
// wakes for sub's scope, or nil.
func (s *Store) registrationFor(sub *Subscription) *Subscription {
	s.mu.Lock()
	defer s.mu.Unlock()
	if e := s.subs[sub.Owner][sub.DeviceID]; e != nil && e.sub.Scope == sub.Scope {
		return e.sub
	}
	return nil
}

// currentSub is the registration a wake-up made for st goes to. A device that
// re-registered (a new endpoint or key, for the same scope) after the wake-up
// was scheduled gets it at its new registration, which st then tracks, so the
// window keeps coalescing; otherwise it is st's own, which send skips once it
// is no longer stored. Once st has been replaced by the new registration's own
// state, that state makes the device's pushes, so st's wake-up stays with its
// old registration and is skipped: the device gets at most one push a window.
func (h *Hub) currentSub(st *deviceState) *Subscription {
	h.mu.Lock()
	sub := st.sub
	h.mu.Unlock()
	current := h.store.registrationFor(sub)
	if current == nil || current == sub {
		return sub
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.states[stateKey(sub)] != st {
		return sub
	}
	if st.sub == sub {
		st.sub = current
	}
	return current
}
