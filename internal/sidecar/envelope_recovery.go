package sidecar

import (
	"context"
	"slices"
	"sync"
)

// envelopeOutages records the bound topics owed a recovery: their side-car
// is down (its health probe failed, or a decision could not connect), or
// their filter was held by a state fault. A topic is recovered once its
// current side-car is reachable again: its health probe succeeds or one of
// its decisions is answered (allow or refuse). Nothing is kept per envelope,
// so one request's own error neither owes nor holds back a recovery.
type envelopeOutages struct {
	mu     sync.Mutex
	owed   map[string]struct{}
	ready  []string
	notify chan struct{}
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

// envelopeUnreachable marks every envelope topic served by svc as owed a
// recovery: its health probe failed.
func (r *Registry) envelopeUnreachable(svc *service) {
	if svc == nil {
		return
	}
	if snapshot := r.bindings.Load(); snapshot != nil {
		for topic, binding := range snapshot[envelopeBinding] {
			if binding.service == svc {
				r.envelopeOutages.owe(topic)
			}
		}
	}
}

// envelopeReachable moves each owed topic now served by svc to ready. An
// owed topic that is no longer bound is dropped.
func (r *Registry) envelopeReachable(svc *service) {
	if svc == nil {
		return
	}
	s := &r.envelopeOutages
	s.mu.Lock()
	defer s.mu.Unlock()
	fired := false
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
