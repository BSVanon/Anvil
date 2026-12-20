package sidecar

import (
	"encoding/json"
	"errors"
	"os"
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

func (r *Registry) persistDecisionBindings(entries []Entry) (bool, error) {
	var saved Entry
	for _, entry := range entries {
		saved.LookupServices = append(saved.LookupServices, entry.LookupServices...)
		saved.AdmissionTopics = append(saved.AdmissionTopics, entry.AdmissionTopics...)
	}
	names := saved.bindingNames()
	bound := len(names[lookupBinding])+len(names[admissionBinding]) != 0
	path := r.decisionBindingsPath()
	if !bound {
		if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
	}
	if err := writeJSON(path, names); err != nil {
		return false, ErrSavedDecisionBindings
	}
	return bound, nil
}

func (r *Registry) restoreDecisionBindings() error {
	var slots []json.RawMessage
	stamp, err := readJSON(r.decisionBindingsPath(), &slots, false)
	if err != nil {
		return ErrSavedDecisionBindings
	}
	if stamp == (fileStamp{}) {
		return nil
	}
	if len(slots) != int(bindingKinds) {
		return ErrSavedDecisionBindings
	}
	var names [bindingKinds][]string
	for i, slot := range slots {
		// A null slot is the writer's representation of an empty list.
		// A null element within a list is not a binding name.
		var values []*string
		if err := json.Unmarshal(slot, &values); err != nil {
			return ErrSavedDecisionBindings
		}
		seen := make(map[string]bool, len(values))
		for _, name := range values {
			if name == nil || seen[*name] {
				return ErrSavedDecisionBindings
			}
			seen[*name] = true
			names[i] = append(names[i], *name)
		}
	}
	entry := Entry{
		LookupServices: names[lookupBinding], AdmissionTopics: names[admissionBinding],
	}
	if err := entry.validateBindingNames(); err != nil {
		return ErrSavedDecisionBindings
	}
	if !r.HasDecisionBindings() {
		r.publishBindings([]Entry{entry}, nil)
		if r.HasDecisionBindings() {
			r.logger.Warn("sidecar registry unavailable; saved decision bindings are in force until a valid registry loads")
		}
	}
	return nil
}

func (r *Registry) rejectDecisionReload(stamp fileStamp, cause error) error {
	var bindingErr *BindingError
	bindingRejected := errors.As(cause, &bindingErr)
	if r.stamp == (fileStamp{}) && r.warning == "" && !r.HasDecisionBindings() {
		if err := r.restoreDecisionBindings(); err != nil {
			return err
		}
		if r.HasDecisionBindings() && !bindingRejected {
			r.stamp, r.warning = stamp, registryWarning
			return cause
		}
	}
	if bindingRejected {
		if r.stamp != stamp || r.warning != registryWarning {
			r.logger.Warn("sidecar decision binding refused", "error", bindingErr)
			r.stamp, r.warning = stamp, registryWarning
		}
		return cause
	}
	if r.HasDecisionBindings() {
		r.record(stamp, registryWarning)
	} else {
		r.publishReload(nil, stamp, registryWarning)
	}
	return cause
}

func (r *Registry) acceptDecisionReload(entries []Entry, stamp fileStamp, cause error) error {
	if cause != nil && r.HasDecisionBindings() {
		r.record(stamp, secretsWarning)
		return cause
	}
	bound, err := r.persistDecisionBindings(entries)
	if err != nil {
		err = r.rejectDecisionReload(stamp, err)
		r.pending = true
		return err
	}
	switch {
	case cause == nil:
		r.publishReload(entries, stamp, "")
	case bound:
		// A valid startup policy applies even when signing is unavailable.
		r.replace(entries)
		r.record(stamp, secretsWarning)
	default:
		r.publishReload(entries, stamp, secretsWarning)
	}
	return cause
}
