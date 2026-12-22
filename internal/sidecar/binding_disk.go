package sidecar

import (
	"encoding/json"
	"errors"
	"maps"
	"path/filepath"
)

var ErrSavedDecisionBindings = errors.New("sidecar saved decision bindings unavailable")

func IsRegistryRejection(err error) bool {
	var bindingErr *BindingError
	return errors.Is(err, errRegistry) || errors.As(err, &bindingErr)
}

func (r *Registry) decisionBindingsPath() string {
	return filepath.Join(filepath.Dir(r.path), "sidecar-decision-bindings.json")
}

func decisionBindingNames(entries []Entry) [bindingKinds][]string {
	var saved Entry
	for _, entry := range entries {
		saved.LookupServices = append(saved.LookupServices, entry.LookupServices...)
		saved.AdmissionTopics = append(saved.AdmissionTopics, entry.AdmissionTopics...)
		saved.EnvelopeTopics = append(saved.EnvelopeTopics, entry.EnvelopeTopics...)
	}
	return saved.bindingNames()
}

func entryWithBindings(names [bindingKinds][]string) Entry {
	return Entry{LookupServices: names[lookupBinding], AdmissionTopics: names[admissionBinding], EnvelopeTopics: names[envelopeBinding]}
}

func hasBindingNames(names [bindingKinds][]string) bool {
	return len(names[lookupBinding])+len(names[admissionBinding])+len(names[envelopeBinding]) != 0
}

func (r *Registry) retainDecisionBindings(policies ...*[bindingKinds][]string) {
	old := r.bindings.Load()
	var next *decisionBindings
	for _, names := range policies {
		if names == nil {
			continue
		}
		for kind, bindings := range *names {
			for _, name := range bindings {
				if old != nil && old[kind][name] != nil {
					continue
				}
				if next == nil {
					next = new(decisionBindings)
					if old != nil {
						for kind, bindings := range *old {
							next[kind] = maps.Clone(bindings)
						}
					}
				}
				if next[kind] == nil {
					next[kind] = make(map[string]*decisionBinding)
				}
				next[kind][name] = &decisionBinding{}
			}
		}
	}
	if next != nil {
		r.bindings.Store(next)
	}
}

func (r *Registry) readSavedDecisionBindings() ([bindingKinds][]string, error) {
	var names [bindingKinds][]string
	var slots []json.RawMessage
	stamp, err := readJSON(r.decisionBindingsPath(), &slots, false)
	if err != nil || stamp != (fileStamp{}) && len(slots) != int(envelopeBinding) {
		return names, ErrSavedDecisionBindings
	}
	if stamp == (fileStamp{}) {
		return names, nil
	}
	for i, slot := range slots {
		// A null slot is the writer's representation of an empty list.
		// A null element within a list is not a binding name.
		var values []*string
		if err := json.Unmarshal(slot, &values); err != nil {
			return [bindingKinds][]string{}, ErrSavedDecisionBindings
		}
		seen := make(map[string]bool, len(values))
		for _, name := range values {
			if name == nil || seen[*name] {
				return [bindingKinds][]string{}, ErrSavedDecisionBindings
			}
			seen[*name] = true
			names[i] = append(names[i], *name)
		}
	}
	if err := entryWithBindings(names).validateBindingNames(); err != nil {
		return [bindingKinds][]string{}, ErrSavedDecisionBindings
	}
	return names, nil
}
