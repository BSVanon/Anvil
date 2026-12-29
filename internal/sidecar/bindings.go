package sidecar

import (
	"context"
	"fmt"
	"maps"
	"strings"
	"sync/atomic"
	"time"
)

type bindingKind int

const (
	lookupBinding bindingKind = iota
	admissionBinding
	envelopeBinding
	bindingKinds
)

var bindingFields = [bindingKinds]string{"lookup_services", "admission_topics", "envelope_topics"}

// BindingCatalog is the node's successfully hosted declarations. Envelope
// topics need no declaration: any valid data topic name can be bound.
type BindingCatalog struct {
	LookupServices, AdmissionTopics map[string]bool
}

// SetBindingCatalog is called at startup before loading the registry.
func (r *Registry) SetBindingCatalog(c BindingCatalog) {
	r.catalog = BindingCatalog{maps.Clone(c.LookupServices), maps.Clone(c.AdmissionTopics)}
}

type BindingError struct {
	message string
	reason  string
}

func (e *BindingError) Error() string          { return e.message }
func (e *BindingError) OperatorReason() string { return e.reason }

func (e Entry) bindingNames() [bindingKinds][]string {
	return [bindingKinds][]string{e.LookupServices, e.AdmissionTopics, e.EnvelopeTopics}
}

func (e Entry) validateBindingNames() error {
	// BRC-87 reserves ls_ for lookup services and tm_ for topic managers.
	prefixes := [bindingKinds]string{"ls_", "tm_"}
	for kind, names := range e.bindingNames() {
		for _, name := range names {
			if bindingKind(kind) == envelopeBinding && IsSystemEnvelopeTopic(name) {
				return &BindingError{ReservedEnvelopeTopicMessage, ReservedEnvelopeTopicMessage}
			}
			if !strings.HasPrefix(name, prefixes[kind]) || len(name) <= len(prefixes[kind]) {
				return &BindingError{fmt.Sprintf("sidecar %q: invalid %s name %q", e.Name, bindingFields[kind], name), "invalid sidecar binding name"}
			}
		}
	}
	return nil
}

func (r *Registry) validateBindings(entries []Entry) error {
	declared := [bindingKinds]map[string]bool{r.catalog.LookupServices, r.catalog.AdmissionTopics}
	var seen [bindingKinds]map[string]string
	for _, entry := range entries {
		for kind, names := range entry.bindingNames() {
			for _, name := range names {
				if bindingKind(kind) != envelopeBinding && !declared[kind][name] {
					return &BindingError{fmt.Sprintf("sidecar %q: %s name %q is not declared and hosted", entry.Name, bindingFields[kind], name), "sidecar binding must name a declared and hosted service or topic"}
				}
				if previous, ok := seen[kind][name]; ok {
					return &BindingError{fmt.Sprintf("sidecar %q: %s name %q already bound by %q", entry.Name, bindingFields[kind], name, previous), "sidecar binding is already assigned"}
				}
				if seen[kind] == nil {
					seen[kind] = make(map[string]string)
				}
				seen[kind][name] = entry.Name
			}
		}
	}
	return nil
}

type decisionBindings [bindingKinds]map[string]*decisionBinding

type decisionBinding struct {
	service  *service
	pause    atomic.Int64
	inFlight atomic.Int32
}

// entry is the bound service's entry, or a default one while the binding has
// no service, so its limits are the built-in values.
func (b *decisionBinding) entry() Entry {
	if b.service == nil {
		return Entry{}
	}
	return b.service.entry
}

func (r *Registry) publishBindings(entries []Entry, services map[string]*service, retain bool) {
	var next *decisionBindings
	old := r.bindings.Load()
	if retain && old != nil {
		next = new(decisionBindings)
		for kind, bindings := range *old {
			next[kind] = make(map[string]*decisionBinding, len(bindings))
			for name := range bindings {
				next[kind][name] = &decisionBinding{}
			}
		}
	}
	for _, entry := range entries {
		for kind, names := range entry.bindingNames() {
			for _, name := range names {
				if next == nil {
					next = new(decisionBindings)
				}
				if next[kind] == nil {
					next[kind] = make(map[string]*decisionBinding)
				}
				svc := services[entry.Name]
				if svc != nil && svc.blocked {
					svc = nil
				}
				binding := &decisionBinding{service: svc}
				if old != nil {
					if previous := old[kind][name]; previous != nil && previous.service == svc {
						binding = previous
					}
				}
				next[kind][name] = binding
			}
		}
	}
	r.bindings.Store(next)
}

func (r *Registry) binding(kind bindingKind, name string) *decisionBinding {
	if r != nil {
		if snapshot := r.bindings.Load(); snapshot != nil {
			return snapshot[kind][name]
		}
	}
	return nil
}

func (r *Registry) AdmissionPaused(topic string) bool {
	binding := r.binding(admissionBinding, topic)
	return binding != nil && (binding.service == nil || binding.pause.Load() > time.Now().UnixNano())
}

func (r *Registry) HasDecisionBindings() bool { return r.bindings.Load() != nil }

func (r *Registry) HasAdmissionBinding(topic string) bool {
	return r.binding(admissionBinding, topic) != nil
}

// HasLookupBinding includes reserved bindings whose sidecar is unavailable.
func (r *Registry) HasLookupBinding(service string) bool {
	return r.binding(lookupBinding, service) != nil
}

type admissionSnapshotKey struct{}

// WithAdmissionSnapshot fixes the admission bindings for one engine submit.
// An edited or removed entry still retires its old generation immediately.
func (r *Registry) WithAdmissionSnapshot(ctx context.Context) context.Context {
	if _, ok := ctx.Value(admissionSnapshotKey{}).(map[string]*decisionBinding); ok {
		return ctx
	}
	var bindings map[string]*decisionBinding
	if snapshot := r.bindings.Load(); snapshot != nil {
		bindings = snapshot[admissionBinding]
	}
	return context.WithValue(ctx, admissionSnapshotKey{}, bindings)
}

func (r *Registry) AdmissionBound(ctx context.Context, topic string) bool {
	return r.admissionFor(ctx, topic) != nil
}

func (r *Registry) admissionFor(ctx context.Context, topic string) *decisionBinding {
	if bindings, ok := ctx.Value(admissionSnapshotKey{}).(map[string]*decisionBinding); ok {
		return bindings[topic]
	}
	return r.binding(admissionBinding, topic)
}
