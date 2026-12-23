package sidecar

import (
	"context"
	"slices"
	"sync"
)

// maxHeldAllOwedTopics bounds the owed topics recorded while every data
// topic is held. Then the node cannot tell which topics were bound, so any
// valid topic name from any peer could otherwise be recorded. A fixed
// maximum is simpler than a list the node does not have; topics past it are
// re-pulled by later catch-ups instead of a recovery reconnect.
const maxHeldAllOwedTopics = 256

// envelopeOutages records the bound topics owed a recovery: their side-car
// is down (a decision could not connect, or its health probe failed after
// the topic refused an envelope retryably), or their filter was held by a
// state fault. A topic is recovered once its current side-car is reachable
// again: its health probe succeeds or one of its decisions is answered
// (allow or refuse). Nothing is kept per envelope, so one request's own
// error neither owes nor holds back a recovery.
//
// refused holds the topics that refused an envelope retryably, without
// outage evidence of their own (an HTTP error status or a timeout), since
// the topic's side-car was last reachable. A failing health probe alone owes
// nothing: it owes only the topics in refused.
type envelopeOutages struct {
	mu      sync.Mutex
	owed    map[string]struct{}
	refused map[string]struct{}
	ready   []string
	notify  chan struct{}
}

func (s *envelopeOutages) signal() chan struct{} {
	if s.notify == nil {
		s.notify = make(chan struct{}, 1)
	}
	return s.notify
}

// owe marks topic as having refused envelopes retryably.
func (s *envelopeOutages) owe(topic string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.owed == nil {
		s.owed = make(map[string]struct{})
	}
	s.owed[topic] = struct{}{}
}

// oweHeldAll marks topic owed while every data topic is held, up to
// maxHeldAllOwedTopics owed topics.
func (s *envelopeOutages) oweHeldAll(topic string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.owed[topic]; !ok && len(s.owed) >= maxHeldAllOwedTopics {
		return
	}
	if s.owed == nil {
		s.owed = make(map[string]struct{})
	}
	s.owed[topic] = struct{}{}
}

// refuse records that topic refused an envelope retryably since its
// side-car was last reachable.
func (s *envelopeOutages) refuse(topic string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.refused == nil {
		s.refused = make(map[string]struct{})
	}
	s.refused[topic] = struct{}{}
}

// envelopeUnreachable is called when svc's health probe failed. It owes the
// topics served by svc that refused an envelope retryably since their
// side-car was last reachable. A probe that fails for good while decisions
// work owes nothing.
func (r *Registry) envelopeUnreachable(svc *service) {
	if svc == nil {
		return
	}
	s := &r.envelopeOutages
	s.mu.Lock()
	defer s.mu.Unlock()
	for topic := range s.refused {
		binding := r.binding(envelopeBinding, topic)
		switch {
		case binding == nil:
			delete(s.refused, topic)
		case binding.service == svc:
			delete(s.refused, topic)
			if s.owed == nil {
				s.owed = make(map[string]struct{})
			}
			s.owed[topic] = struct{}{}
		}
	}
}

// envelopeReachable moves each owed topic now served by svc to ready, and
// forgets the earlier refusals of its topics. An owed or refused topic that
// is no longer bound is dropped.
func (r *Registry) envelopeReachable(svc *service) {
	if svc == nil {
		return
	}
	s := &r.envelopeOutages
	s.mu.Lock()
	defer s.mu.Unlock()
	fired := false
	for topic := range s.refused {
		if binding := r.binding(envelopeBinding, topic); binding == nil || binding.service == svc {
			delete(s.refused, topic)
		}
	}
	for topic := range s.owed {
		binding := r.binding(envelopeBinding, topic)
		switch {
		case binding == nil:
			delete(s.owed, topic)
		case binding.service == svc:
			delete(s.owed, topic)
			if !slices.Contains(s.ready, topic) {
				s.ready = append(s.ready, topic)
			}
			fired = true
		}
	}
	if fired {
		select {
		case s.signal() <- struct{}{}:
		default:
		}
	}
}

// RunEnvelopeRecovery calls recovered, outside every registry lock, for each
// topic whose side-car is reachable again after refusing envelopes.
func (r *Registry) RunEnvelopeRecovery(ctx context.Context, recovered func(string)) {
	s := &r.envelopeOutages
	s.mu.Lock()
	notify := s.signal()
	s.mu.Unlock()
	for {
		select {
		case <-ctx.Done():
			return
		case <-notify:
		}
		s.mu.Lock()
		topics := s.ready
		s.ready = nil
		s.mu.Unlock()
		for _, topic := range topics {
			if ctx.Err() != nil {
				return
			}
			recovered(topic)
		}
	}
}
