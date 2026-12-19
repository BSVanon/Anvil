package envelope

// SetSidecarEvents installs the side-car event hook. subscribed is checked
// before anything else, so an unsubscribed node does no event work at all.
func (s *Store) SetSidecarEvents(subscribed func() bool, record func(topic, signer string, private bool, hash func() string)) {
	s.sidecarEvents.Store(&sidecarHook{subscribed: subscribed, record: record})
}

type sidecarHook struct {
	subscribed func() bool
	record     func(topic, signer string, private bool, hash func() string)
}

// sidecarWatching reports whether a side-car wants stored-envelope events.
func (s *Store) sidecarWatching() bool {
	hook := s.sidecarEvents.Load()
	return hook != nil && hook.subscribed()
}

// recordStoredEnvelope reports a newly stored envelope. prior is the envelope
// the write replaced: an identical re-ingest (same order ID) stored nothing
// new and raises no event, unless its TTL, Private or Durable setting changed
// or the prior one had already expired. Callers check sidecarWatching first.
func (s *Store) recordStoredEnvelope(env, prior *Envelope) {
	hook := s.sidecarEvents.Load()
	if hook == nil || !hook.subscribed() {
		return
	}
	if prior != nil && sameStoredEnvelope(prior, env) {
		return
	}
	hook.record(env.Topic, env.Pubkey, env.Private, func() string { return envelopeOrderID(env) })
}

// sameStoredEnvelope reports whether env re-ingests what prior already holds:
// the same order ID, the same visibility, lifetime and storage class, and a
// prior that is still live.
func sameStoredEnvelope(prior, env *Envelope) bool {
	return envelopeOrderID(prior) == envelopeOrderID(env) &&
		prior.TTL == env.TTL && prior.Private == env.Private && prior.Durable == env.Durable &&
		!prior.IsExpired()
}
