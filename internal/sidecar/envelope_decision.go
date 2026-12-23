package sidecar

import (
	"context"
	"errors"
	"slices"
)

const (
	envelopeRequestCap = 1 << 20

	// EnvelopeTooLargeCode is the permanent refusal of an envelope whose
	// filter request would exceed envelopeRequestCap. It is never retryable.
	EnvelopeTooLargeCode    = "ERR_SIDECAR_FILTER_ENVELOPE_TOO_LARGE"
	EnvelopeTooLargeMessage = "Envelope too large for its topic filter."
)

var (
	ErrEnvelopeRefused = errors.New("sidecar refused envelope")
	// ErrEnvelopeTooLarge does not satisfy ErrFilterUnavailable: retrying the
	// same envelope can never succeed.
	ErrEnvelopeTooLarge = errors.New("envelope exceeds the filter request cap")
)

type encodedEnvelopeDecision []byte

// filterBusyError is a local max_concurrent refusal. It is retryable, it is
// not an outage of the side-car, and it is never recorded as one.
type filterBusyError struct{}

func (filterBusyError) Error() string        { return "sidecar filter at local capacity" }
func (filterBusyError) Is(target error) bool { return target == ErrFilterUnavailable }
func (filterBusyError) LocalCapacity() bool  { return true }

// EnvelopeTopicBound reports whether envelopes on topic must be admitted by
// a filter. Topics held after a state fault count as bound.
func (r *Registry) EnvelopeTopicBound(topic string) bool {
	return r.binding(envelopeBinding, topic) != nil || r.holdsAllEnvelopeTopics(topic)
}

func (r *Registry) BoundEnvelopeTopics() []string {
	if r == nil {
		return nil
	}
	var topics []string
	if snapshot := r.bindings.Load(); snapshot != nil {
		for topic := range snapshot[envelopeBinding] {
			topics = append(topics, topic)
		}
	}
	slices.Sort(topics)
	return topics
}

// EnvelopeCapacityFree reports whether topic's filter has a free decision
// slot. A topic without a usable side-car has no capacity limit to wait for.
func (r *Registry) EnvelopeCapacityFree(topic string) bool {
	binding := r.binding(envelopeBinding, topic)
	if binding == nil || binding.service == nil {
		return true
	}
	return binding.inFlight.Load() < int32(binding.service.entry.MaxConcurrent)
}

// AdmitEnvelope asks a bound side-car after the caller has validated the
// envelope. The decision slot is taken before marshal runs, so concurrent
// callers cannot each encode a request past max_concurrent. A topic is
// marked for recovery only on evidence of an outage: a held binding, or a
// decision that could not reach the side-car at all. An HTTP error status or
// a timeout on one envelope is refused retryably and marks nothing owed: it
// is only remembered, so that a later failing health probe, which says the
// side-car is down, owes the topic.
func (r *Registry) AdmitEnvelope(ctx context.Context, topic string, marshal func() ([]byte, error)) error {
	binding := r.binding(envelopeBinding, topic)
	if binding == nil {
		if r.holdsAllEnvelopeTopics(topic) {
			r.envelopeOutages.oweHeldAll(topic) // re-pulled once the state is repaired
			return errFilterUnreachable
		}
		return nil
	}
	if binding.service == nil {
		r.envelopeOutages.owe(topic) // a held binding: no request is made
		return errFilterUnreachable
	}
	release, err := binding.acquire()
	if err != nil {
		if errors.Is(err, errFilterUnreachable) {
			r.envelopeOutages.owe(topic)
		}
		return err
	}
	defer release()
	body, err := marshal()
	if err != nil || len(body) > envelopeRequestCap {
		return ErrEnvelopeTooLarge
	}
	admit, err := r.decideEnvelopeHeld(ctx, topic, binding, body)
	if err != nil {
		if ctx.Err() == nil {
			if errors.Is(err, errFilterUnreachable) {
				r.envelopeOutages.owe(topic)
			} else {
				r.envelopeOutages.refuse(topic) // owed only if its probe then fails
			}
		}
		return ErrFilterUnavailable
	}
	r.envelopeReachable(binding.service)
	if !admit {
		return ErrEnvelopeRefused
	}
	return nil
}

func (r *Registry) decideEnvelopeHeld(ctx context.Context, topic string, binding *decisionBinding, body []byte) (bool, error) {
	var admit *bool
	err := r.decideHeld(ctx, binding.service, "/anvil/admit-envelope", encodedEnvelopeDecision(body), envelopeRequestCap, filterResponseCap, "admit", &admit)
	if err == nil && (admit == nil || r.binding(envelopeBinding, topic) != binding) {
		err = ErrFilterUnavailable
	}
	if err != nil {
		return false, err
	}
	return *admit, nil
}
